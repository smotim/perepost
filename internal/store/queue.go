package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/smotim/perepost/internal/post"
)

const (
	// AlbumWait is how long to wait for the next part of an album before sending it.
	AlbumWait = 2 * time.Second

	albumPrefix   = "album:"
	changePrefix  = "change:"
	messagePrefix = "message:"
)

// MessageKey is the queue key of a single message.
func MessageKey(mid string) string { return messagePrefix + mid }

// AlbumKey is the common queue key of every part of a Telegram album.
func AlbumKey(group string) string { return albumPrefix + group }

// Pending is a queued post: all parts of an album, or a change of an earlier post.
type Pending struct {
	Key      string
	Payloads [][]byte
	Removed  bool    // the author has removed the post, or the original of the edit
	Change   *Change // for a change; nil when it cannot be read
	Root     string  // for a change: the post it belongs to
	row      int64   // last included row, so an arrival during delivery stays in the queue
	received int64   // when that row came, in milliseconds
}

// Found reports that the queue had something to process. An echo of
// perepost's own copy is found with no payloads.
func (p Pending) Found() bool    { return p.row != 0 }
func (p Pending) IsAlbum() bool  { return strings.HasPrefix(p.Key, albumPrefix) }
func (p Pending) IsChange() bool { return strings.HasPrefix(p.Key, changePrefix) }

// Enqueue saves a post for the worker. It can come after its own edit: MAX
// repeats the updates it could not deliver. That edit finds nothing to change,
// so one more is queued behind the post. It has the oldest text there is, and
// Latest gives it the newest.
func (s *Store) Enqueue(ctx context.Context, source post.Key, mid, key string, payload []byte, received time.Time) error {
	return failure(s.tx(ctx, func(tx *sql.Tx) error {
		added, err := insert(ctx, tx, source, mid, key, payload, received)
		if err != nil || !added {
			return err
		}
		change := changePrefix + mid
		var edited bool
		// ';' comes right after ':', so everything between is a change of this post.
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM inbox WHERE source = ? AND mid > ? AND mid < ?)`,
			source.String(), change+":", change+";").Scan(&edited); err != nil || !edited {
			return err
		}
		edit, err := json.Marshal(Change{Mid: mid, Group: key, Message: payload})
		if err != nil {
			return err
		}
		change += ":again"
		_, err = insert(ctx, tx, source, change, change, edit, received)

		return err
	}))
}

// insert reports whether the update has not been saved before.
func insert(ctx context.Context, tx *sql.Tx, source post.Key, mid, key string, payload []byte, received time.Time) (added bool, err error) {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO inbox(source, mid, post, payload, received) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (source, mid) DO NOTHING
	`, source.String(), mid, key, payload, received.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()

	return n > 0, err
}

const finished = `('done', 'failed', 'uncertain')`

func keyList(keys []post.Key) string {
	names := make([]string, len(keys))
	for i, key := range keys {
		names[i] = key.String()
	}
	list, _ := json.Marshal(names) // strings always marshal

	return string(list)
}

// Next returns the earliest post that has work for one of the ready
// destinations, or that is finished everywhere and only has to leave the
// queue. A destination that is not ready keeps its place: its posts wait while
// the others go on. While a publication into the source is in flight or
// unknown, nothing is returned: it might be perepost's own copy.
func (s *Store) Next(ctx context.Context, source post.Key, now time.Time, all, ready []post.Key) (Pending, error) {
	var p Pending
	asked := time.Now()
	// In one transaction: a late part that comes in between would join an album
	// some of the destinations already have.
	err := s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, splitLateParts)
		if err != nil {
			return err
		}
		if p, err = pick(ctx, tx, source, all, ready); err == nil && p.IsChange() {
			err = readChange(ctx, tx, source, &p)
		}

		return err
	})
	if err != nil {
		return Pending{}, failure(err)
	}
	// The last part can be newer than now: it came while the database was busy,
	// and the others are right behind it. With a larger difference the clock was
	// set back, there is no use in waiting for it to catch up.
	if age := now.Sub(time.UnixMilli(p.received)); p.IsAlbum() && age < AlbumWait && -age < AlbumWait+time.Since(asked) {
		return Pending{}, nil
	}

	return p, nil
}

func pick(ctx context.Context, tx *sql.Tx, source post.Key, all, ready []post.Key) (Pending, error) {
	var p Pending
	err := tx.QueryRowContext(ctx, `
		SELECT post FROM inbox
		WHERE source = ?1 AND payload IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM deliveries WHERE destination = inbox.source AND state IN ('sending', 'uncertain')
		) AND (
			EXISTS (
				SELECT 1 FROM json_each(?2) AS ready WHERE NOT EXISTS (
					SELECT 1 FROM deliveries d
					WHERE d.source = inbox.source AND d.post = inbox.post AND d.destination = ready.value AND d.state IN `+finished+`
				)
			) OR NOT EXISTS (
				SELECT 1 FROM json_each(?3) AS dst WHERE NOT EXISTS (
					SELECT 1 FROM deliveries d
					WHERE d.source = inbox.source AND d.post = inbox.post AND d.destination = dst.value AND d.state IN `+finished+`
				)
			)
		) ORDER BY rowid LIMIT 1
	`, source.String(), keyList(ready), keyList(all)).Scan(&p.Key)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT rowid, payload, received, removed, EXISTS (
			SELECT 1 FROM published WHERE channel = inbox.source AND mid = inbox.mid
		) FROM inbox
		WHERE source = ? AND post = ? AND payload IS NOT NULL ORDER BY rowid
	`, source.String(), p.Key)
	if err != nil {
		return p, err
	}
	defer func() { _ = rows.Close() }()
	p.Removed = true // unless a part of it is still there
	for rows.Next() {
		var payload []byte
		var removed, echo bool
		if err := rows.Scan(&p.row, &payload, &p.received, &removed, &echo); err != nil {
			return p, err
		}
		p.Removed = p.Removed && removed
		if !echo {
			p.Payloads = append(p.Payloads, payload)
		}
	}

	return p, rows.Err()
}

// Unfinished returns the destinations the post still has to reach.
func (s *Store) Unfinished(ctx context.Context, source post.Key, key string, destinations []post.Key) ([]post.Key, error) {
	var left []post.Key
	for _, dst := range destinations {
		state, err := s.state(ctx, source, key, dst)
		if err != nil {
			return nil, err
		}
		if !state.final() {
			left = append(left, dst)
		}
	}

	return left, nil
}

// keep saves the contents of queued posts that did not reach some destination,
// for Redeliver. The posts are chosen by the condition that follows.
const keep = `
	INSERT OR REPLACE INTO kept(source, mid, post, payload)
	SELECT source, mid, post, payload FROM inbox
	WHERE payload IS NOT NULL AND EXISTS (
		SELECT 1 FROM deliveries d WHERE d.source = inbox.source AND d.post = inbox.post AND d.state IN ('failed', 'uncertain')
	) AND `

// freezeAlbums is FreezeAlbum for albums that leave the queue, perhaps without
// a single attempt. It is followed by a condition too.
const freezeAlbums = `
	INSERT OR IGNORE INTO album_parts(source, post, mid, payload)
	SELECT source, post, mid, payload FROM inbox
	WHERE payload IS NOT NULL AND post GLOB 'album:*'
	AND NOT EXISTS (SELECT 1 FROM published WHERE channel = inbox.source AND mid = inbox.mid) AND `

// Complete takes a processed post out of the queue. If it did not reach some
// destination, its contents are kept.
func (s *Store) Complete(ctx context.Context, source post.Key, p Pending) error {
	const processed = `source = ?1 AND post = ?2 AND rowid <= ?3`

	return failure(s.tx(ctx, func(tx *sql.Tx) error {
		if err := execAll(ctx, tx, []string{
			keep + processed,
			freezeAlbums + processed,
			`UPDATE inbox SET payload = NULL WHERE ` + processed,
		}, source.String(), p.Key, p.row); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM failures WHERE source = ? AND post = ?`, source.String(), p.Key)

		return err
	}))
}

// RecordCrash counts a crash while processing a post. The count survives the
// restart that follows, so a post that crashes every time is eventually skipped
// instead of restarting the service forever.
func (s *Store) RecordCrash(ctx context.Context, source post.Key, key string) (int, error) {
	ctx, cancel := saving(ctx)
	defer cancel()
	var count int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO failures(source, post, count) VALUES (?, ?, 1)
		ON CONFLICT (source, post) DO UPDATE SET count = count + 1
		RETURNING count
	`, source.String(), key).Scan(&count)

	return count, failure(err)
}

func (s *Store) Crashes(ctx context.Context, source post.Key, key string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT count FROM failures WHERE source = ? AND post = ?`, source.String(), key).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}

	return count, failure(err)
}
