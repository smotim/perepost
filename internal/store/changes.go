package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/smotim/perepost/internal/post"
)

// ChangeRemoved is the Change.Kind of a deleted original. Any other kind is an
// edit. The values are stored in the queue, so they do not change.
const ChangeRemoved = "message_removed"

// Change is an edit or a removal of an original post.
type Change struct {
	Kind     string
	Mid      string
	Group    string // queue key of the original; empty for a single message
	At       int64
	Sequence int64
	Message  json.RawMessage
}

// Root is the queue key of the original post.
func (c Change) Root() string {
	if c.Group != "" {
		return c.Group
	}

	return MessageKey(c.Mid)
}

func (c Change) InAlbum() bool { return strings.HasPrefix(c.Group, albumPrefix) }

// EnqueueChange queues a change under a key that names the message, for the
// admin, and is the same when the platform repeats the update. A removal is
// known at once, before its turn comes: the post may still be waiting, or may
// even come after its own removal.
func (s *Store) EnqueueChange(ctx context.Context, source post.Key, event Change) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if event.Kind == ChangeRemoved {
		if err := s.exec(ctx, `
			INSERT INTO inbox(source, mid, post, received, removed) VALUES (?, ?, ?, ?, 1)
			ON CONFLICT (source, mid) DO UPDATE SET removed = 1
		`, source.String(), event.Mid, event.Root(), time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	sum := sha256.Sum256(payload)
	key := fmt.Sprintf("%s%s:%x", changePrefix, event.Mid, sum[:8])

	return s.Enqueue(ctx, source, key, key, payload, time.Now())
}

// readChange reads a queued change and finds the post it belongs to: a late
// part of an album is a post of its own.
func readChange(ctx context.Context, tx *sql.Tx, source post.Key, p *Pending) error {
	var event Change
	if json.Unmarshal(p.Payloads[0], &event) != nil {
		return nil // the caller sees that there is no change
	}
	p.Change, p.Root = &event, event.Root()
	var removed bool
	err := tx.QueryRowContext(ctx, `SELECT post, removed FROM inbox WHERE source = ? AND mid = ?`,
		source.String(), event.Mid).Scan(&p.Root, &removed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // from before perepost
	}
	p.Removed = removed && event.Kind != ChangeRemoved

	return err
}

// Latest gives the change the latest known version of the message. Edits can
// come out of order, and an edit that waited for its destination can be older
// than the one the others have got since. A removal does not make the edits
// before it old: a channel that keeps the copies of removed posts still has to
// get them. There is nothing to apply when the change is an echo of perepost's
// own one, or when the latest edit was applied by version 0.3, which did not
// save the message.
func (s *Store) Latest(ctx context.Context, source post.Key, event Change) (*Change, error) {
	var echo bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM published WHERE channel = ? AND mid = ?)`,
		source.String(), event.Mid).Scan(&echo); err != nil || echo {
		return nil, failure(err)
	}
	if event.Kind == ChangeRemoved {
		return &event, nil
	}
	var message []byte
	// In one transaction: Prune may take the text for a forgotten one.
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO revisions(source, mid, stamp, seq, message) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (source, mid) DO UPDATE SET stamp = excluded.stamp, seq = excluded.seq, message = excluded.message
			WHERE (excluded.stamp, excluded.seq) >= (stamp, seq)
		`, source.String(), event.Mid, event.At, event.Sequence, []byte(event.Message)); err != nil {
			return err
		}

		return tx.QueryRowContext(ctx, `SELECT message FROM revisions WHERE source = ? AND mid = ?`,
			source.String(), event.Mid).Scan(&message)
	})
	if err != nil || message == nil {
		return nil, failure(err)
	}
	event.Message = message

	return &event, nil
}

// FreezeAlbum saves the parts of an album and returns the saved set. The first
// attempt freezes it: a resumed delivery must use the same parts even if more
// of them arrived, or some were edited, in the meantime.
func (s *Store) FreezeAlbum(ctx context.Context, source post.Key, key string, payloads [][]byte) ([][]byte, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, payload := range payloads {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO album_parts(source, post, mid, payload) VALUES (?, ?, json_extract(?, '$.message_id'), ?)
				ON CONFLICT DO NOTHING
			`, source.String(), key, string(payload), payload); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return nil, failure(err)
	}

	return s.albumPayloads(ctx, source, key, `payload`)
}

// splitLateParts makes album parts that arrived after the first attempt, or
// after the album has left the queue, posts of their own. The parts that were
// there are frozen, so a resumed delivery keeps the same publication order.
const splitLateParts = `
	UPDATE inbox SET post = post || '#' || mid
	WHERE payload IS NOT NULL
	AND EXISTS (SELECT 1 FROM album_parts WHERE source = inbox.source AND post = inbox.post)
	AND NOT EXISTS (SELECT 1 FROM album_parts WHERE source = inbox.source AND post = inbox.post AND mid = inbox.mid)`

func (s *Store) albumPayloads(ctx context.Context, source post.Key, key, version string) ([][]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+version+` FROM album_parts WHERE source = ? AND post = ? ORDER BY CAST(mid AS INTEGER)`,
		source.String(), key)
	if err != nil {
		return nil, failure(err)
	}
	defer func() { _ = rows.Close() }()
	var payloads [][]byte
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, failure(err)
		}
		payloads = append(payloads, payload)
	}

	return payloads, failure(rows.Err())
}

// ReviseAlbum saves the new version of an album part and returns the album with
// the latest version of every part, or nothing when the part is unknown. The
// original stays for the destinations that have not received the album yet.
func (s *Store) ReviseAlbum(ctx context.Context, source post.Key, root string, event Change) ([][]byte, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE album_parts SET edited = ? WHERE source = ? AND post = ? AND mid = ?`,
		[]byte(event.Message), source.String(), root, event.Mid)
	if err != nil {
		return nil, failure(err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return nil, failure(err)
	}

	return s.albumPayloads(ctx, source, root, `coalesce(edited, payload)`)
}
