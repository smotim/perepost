package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/smotim/perepost/internal/post"
)

// State of a post at one destination. The values are stored.
type State string

const (
	untouched State = ""
	sending   State = "sending" // a request is in flight
	partial   State = "partial" // nothing is in flight, the rest may be sent
	Done      State = "done"
	Failed    State = "failed"    // will not be sent again without the operator
	Uncertain State = "uncertain" // the platform may have published it
)

func (s State) final() bool { return s == Done || s == Failed || s == Uncertain }

var (
	// ErrUnknownOutcome means the last request may have published the message.
	ErrUnknownOutcome = errors.New("результат публикации неизвестен (см. README)")
	// ErrPlanChanged means the published parts do not match the post any more.
	ErrPlanChanged = errors.New("состав частей поста изменился: продолжение публикации остановлено")
)

func (s *Store) state(ctx context.Context, source post.Key, key string, dst post.Key) (State, error) {
	var state State
	err := s.db.QueryRowContext(ctx, `SELECT state FROM deliveries WHERE source = ? AND post = ? AND destination = ?`,
		source.String(), key, dst.String()).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return untouched, nil
	}

	return state, failure(err)
}

// Delivery is one post on its way to one destination.
type Delivery struct {
	Store       *Store
	Source      post.Key
	Post        string
	Root        string // for a change: the post whose copy it changes
	Destination post.Key
}

// String gives the names the recovery commands take.
func (d Delivery) String() string {
	return fmt.Sprintf("source=%s post=%s destination=%s", d.Source, d.Post, d.Destination)
}

func (d Delivery) root() string { return cmp.Or(d.Root, d.Post) }

func (d Delivery) args(rest ...any) []any {
	return append([]any{d.Source.String(), d.Post, d.Destination.String()}, rest...)
}

// upsert writes the state of a delivery and whether the admin knows it.
const upsert = `INSERT INTO deliveries(source, post, destination, state, root, reported) VALUES (?, ?, ?, ?, nullif(?, ''), ?)
	ON CONFLICT (source, post, destination) DO UPDATE SET state = excluded.state, root = excluded.root, reported = excluded.reported `

// published counts the parts that already went out for this very post. What an
// edit adds is stored under Root, so for the edit itself the count is always
// zero: it looks at Copies to find out what is still missing.
func (d Delivery) published(ctx context.Context) (int, error) {
	var count int
	err := d.Store.db.QueryRowContext(ctx, `SELECT count(*) FROM mirrors WHERE source = ? AND post = ? AND destination = ?`, d.args()...).Scan(&count)

	return count, failure(err)
}

// Plan remembers what is about to be published. A retry can end up with a
// different set of attachments; a saved prefix must not be applied to it, since
// its offsets no longer identify the same messages. Plans hold stable IDs, not
// upload tokens or URLs. linked tells that the copy ends with a link to the
// original.
func (d Delivery) Plan(ctx context.Context, messages []post.Message, linked bool) error {
	type media struct {
		ID   string
		Kind post.Kind
	}
	type part struct {
		Text     string
		Entities []post.Entity
		Media    []media
		Quiet    bool
		Preview  bool
	}
	plan := make([]part, len(messages))
	for i, m := range messages {
		plan[i] = part{Text: m.Text, Entities: m.Entities, Quiet: m.Quiet, Preview: m.Preview}
		for _, a := range m.Media {
			plan[i].Media = append(plan[i].Media, media{a.SourceID, a.Kind})
		}
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(encoded))
	var previous string
	err = d.Store.db.QueryRowContext(ctx, `SELECT fingerprint FROM delivery_plans WHERE source = ? AND post = ? AND destination = ?`,
		d.args()...).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return failure(err)
	}
	if previous == fingerprint {
		return nil
	}
	count, err := d.published(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return ErrPlanChanged
	}
	// No publication took place: a cancellation before the first request must
	// not freeze a degraded media plan forever.
	return d.Store.exec(ctx, `
		INSERT INTO delivery_plans(source, post, destination, fingerprint, linked) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (source, post, destination) DO UPDATE SET fingerprint = excluded.fingerprint, linked = excluded.linked
	`, d.args(fingerprint, linked)...)
}

// Linked reports whether the copy of the original ends with a link to it.
func (d Delivery) Linked(ctx context.Context) (bool, error) {
	var linked bool
	err := d.Store.db.QueryRowContext(ctx, `SELECT linked FROM delivery_plans WHERE source = ? AND post = ? AND destination = ?`,
		d.Source.String(), d.root(), d.Destination.String()).Scan(&linked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return linked, failure(err)
}

// Send publishes the messages one by one and journals each. Parts published
// before an interruption are not repeated. The last part settles the delivery
// at once: the other destinations can take minutes more, and an interruption
// must not prepare the post for this one again. An error matching
// post.ErrRejected certainly published nothing, so the delivery can go on
// later; after ErrUnknownOutcome it is final. The caller settles any other
// result with Finish.
func (d Delivery) Send(ctx context.Context, messages []post.Message, send func(context.Context, post.Message) ([]string, error)) error {
	state, err := d.Store.state(ctx, d.Source, d.Post, d.Destination)
	if err != nil {
		return err
	}
	if state.final() {
		return nil
	}
	skip, err := d.published(ctx)
	if err != nil {
		return err
	}
	for i, m := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if skip > 0 {
			if skip < len(m.Copies) || len(m.Copies) == 0 { // a published album would be cut in two
				return ErrPlanChanged
			}
			skip -= len(m.Copies)

			continue
		}
		if err := d.set(ctx, sending, nil, nil); err != nil {
			return err
		}
		ids, err := send(ctx, m)
		if err == nil && len(ids) == 0 {
			err = errors.New("платформа не вернула id опубликованных сообщений")
		}
		state := partial
		switch {
		case err == nil && i == len(messages)-1:
			state = Done
		case err != nil && !errors.Is(err, post.ErrRejected):
			state = Uncertain
			err = fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		if saveErr := d.set(ctx, state, ids, m.Copies); saveErr != nil {
			return saveErr
		}
		if err != nil {
			return fmt.Errorf("сообщение %d из %d: %w", i+1, len(messages), err)
		}
	}
	if skip > 0 {
		return ErrPlanChanged
	}

	return nil
}

// Finish settles the delivery unless its outcome is already final. The admin
// has been told if it failed.
func (d Delivery) Finish(ctx context.Context, state State) error {
	ctx, cancel := saving(ctx)
	defer cancel()

	return d.Store.exec(ctx, upsert+`WHERE state NOT IN `+finished, d.args(state, d.Root, true)...)
}

func (d Delivery) set(ctx context.Context, state State, ids []string, kinds []post.CopyKind) error {
	ctx, cancel := saving(ctx)
	defer cancel()

	return failure(d.Store.tx(ctx, func(tx *sql.Tx) error {
		for i, id := range ids {
			if id == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO published(channel, mid) VALUES (?, ?) ON CONFLICT DO NOTHING`, d.Destination.String(), id); err != nil {
				return err
			}
			if i < len(kinds) {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO mirrors(source, post, destination, mid, kind) VALUES (?, ?, ?, ?, ?)
					ON CONFLICT (destination, mid) DO NOTHING
				`, d.Source.String(), d.root(), d.Destination.String(), id, kinds[i]); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, upsert, d.args(state, d.Root, false)...)

		return err
	}))
}

// Gap is a delivery that has left the copy of its original incomplete.
type Gap struct {
	Delivery
	Unknown bool // the channel may hold parts perepost does not know about
	Manual  bool // these parts were published by the operator
}

// Gap finds out what is wrong with the copy of the original and returns nil
// when nothing is. Version 0.3 did not save which post an edit belonged to: one
// with an unknown outcome may have added the very part that is going to be
// added now.
func (d Delivery) Gap(ctx context.Context, adding bool) (*Gap, error) {
	gap := Gap{Delivery: Delivery{Store: d.Store, Source: d.Source, Destination: d.Destination}}
	err := d.Store.db.QueryRowContext(ctx, `
		SELECT post, state = 'uncertain' OR manual AS unknown, manual FROM deliveries
		WHERE source = ?1 AND destination = ?3 AND (
			post = ?2 AND state <> 'done'
			OR (post = ?2 OR root = ?2) AND (state = 'uncertain' OR manual)
			OR ?4 AND post GLOB 'change:*' AND root IS NULL AND state = 'uncertain'
		) ORDER BY unknown DESC, rowid LIMIT 1
	`, d.Source.String(), d.root(), d.Destination.String(), adding).Scan(&gap.Post, &gap.Unknown, &gap.Manual)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	return &gap, failure(err)
}

// Copies lists the known copies of the original in the order of publication.
func (d Delivery) Copies(ctx context.Context) ([]post.Copy, error) {
	rows, err := d.Store.db.QueryContext(ctx, `
		SELECT mid, kind, leaving FROM mirrors WHERE source = ? AND post = ? AND destination = ? ORDER BY rowid
	`, d.Source.String(), d.root(), d.Destination.String())
	if err != nil {
		return nil, failure(err)
	}
	defer func() { _ = rows.Close() }()
	var copies []post.Copy
	for rows.Next() {
		var c post.Copy
		if err := rows.Scan(&c.ID, &c.Kind, &c.Leaving); err != nil {
			return nil, failure(err)
		}
		copies = append(copies, c)
	}

	return copies, failure(rows.Err())
}

// MarkLeaving notes that perepost is about to delete the copy, or that the copy
// is still in use. When the outcome of the request stays unknown, the missing
// part is not taken for one removed by the channel's administrator.
func (d Delivery) MarkLeaving(ctx context.Context, c post.Copy, leaving bool) error {
	return d.Store.exec(ctx, `UPDATE mirrors SET leaving = ? WHERE destination = ? AND mid = ?`, leaving, d.Destination.String(), c.ID)
}

// Forget removes a deleted copy.
func (d Delivery) Forget(ctx context.Context, c post.Copy) error {
	return d.Store.exec(ctx, `DELETE FROM mirrors WHERE destination = ? AND mid = ?`, d.Destination.String(), c.ID)
}

// Withdraw settles whatever of the original was not delivered: its author has
// removed it, so Redeliver must not publish it any more.
func (d Delivery) Withdraw(ctx context.Context) error {
	return d.Store.exec(ctx, `
		UPDATE deliveries SET state = 'done'
		WHERE source = ?1 AND destination = ?3 AND (post = ?2 OR root = ?2) AND state = 'failed'
	`, d.Source.String(), d.root(), d.Destination.String())
}

// Blocked returns an error while the outcome of a publication into the channel
// is unknown: posts are not relayed from it until the operator checks.
func (s *Store) Blocked(ctx context.Context, channel post.Key) error {
	var blocked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deliveries WHERE destination = ? AND state = 'uncertain')`, channel.String()).Scan(&blocked)
	if err == nil && blocked {
		return fmt.Errorf("приём постов %s приостановлен до проверки результата публикации", channel)
	}

	return failure(err)
}

// Unreported lists the deliveries that ended in this state and the admin has
// not been told about: those failed by Reroute, or left with an unknown outcome
// by a process that died or was stopping at the time.
func (s *Store) Unreported(ctx context.Context, state State) ([]Delivery, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source, post, destination FROM deliveries WHERE state = ? AND NOT reported ORDER BY rowid`, state)
	if err != nil {
		return nil, failure(err)
	}
	defer func() { _ = rows.Close() }()
	var list []Delivery
	for rows.Next() {
		d := Delivery{Store: s}
		var source, destination string
		if err := rows.Scan(&source, &d.Post, &destination); err != nil {
			return nil, failure(err)
		}
		if d.Source, err = post.ParseKey(source); err != nil {
			return nil, failure(err)
		}
		if d.Destination, err = post.ParseKey(destination); err != nil {
			return nil, failure(err)
		}
		list = append(list, d)
	}

	return list, failure(rows.Err())
}

// Reported marks what became of these deliveries as known to the admin.
func (s *Store) Reported(ctx context.Context, deliveries ...Delivery) error {
	ctx, cancel := saving(ctx)
	defer cancel()

	return failure(s.tx(ctx, func(tx *sql.Tx) error {
		for _, d := range deliveries {
			if _, err := tx.ExecContext(ctx, `UPDATE deliveries SET reported = 1 WHERE source = ? AND post = ? AND destination = ?`, d.args()...); err != nil {
				return err
			}
		}

		return nil
	}))
}

// Resolve closes a delivery the operator has inspected and completed or
// intentionally stopped. Known copies stay, additional IDs are registered so
// their echoes are suppressed when queue processing resumes. Which parts they
// are is unknown, so the copy is not edited any more.
func (s *Store) Resolve(ctx context.Context, source, key, destination string, ids []string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE deliveries SET state = 'failed', reported = 1, manual = ?
			WHERE source = ? AND post = ? AND destination = ? AND state IN ('uncertain', 'partial', 'failed')
		`, len(ids) > 0, source, key, destination)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count != 1 {
			return errors.New("незавершённая публикация с такими SOURCE, POST и DESTINATION не найдена")
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO published(channel, mid) VALUES (?, ?) ON CONFLICT DO NOTHING`, destination, id); err != nil {
				return err
			}
		}

		return nil
	})
}

// Redeliver returns an undelivered post to the queue for one destination. The
// operator has made sure that the part with the unknown outcome is not there.
// Parts known to be published are not repeated. The edits that were refused
// because the copy was incomplete come back too and follow the post.
func (s *Store) Redeliver(ctx context.Context, source, key, destination string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var root string
		err := tx.QueryRowContext(ctx, `
			UPDATE deliveries SET state = 'partial', reported = 0, manual = 0
			WHERE source = ? AND post = ? AND destination = ? AND state IN ('uncertain', 'failed')
			RETURNING coalesce(root, post)
		`, source, key, destination).Scan(&root)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("неотправленный пост с такими SOURCE, POST и DESTINATION не найден: возможно, он уже ушёл или его оригинал удалён")
		}
		if err != nil {
			return err
		}
		for _, query := range []string{
			`UPDATE deliveries SET state = 'partial'
			WHERE source = ?1 AND root = ?2 AND destination = ?3 AND state = 'failed' AND NOT manual`,
			`UPDATE inbox SET payload = kept.payload FROM kept JOIN deliveries d USING (source, post)
			WHERE inbox.source = d.source AND inbox.mid = kept.mid
			AND d.source = ?1 AND (d.post = ?2 OR d.root = ?2) AND d.destination = ?3 AND d.state = 'partial'`,
			// They get an attempt even if the earlier ones have crashed.
			`DELETE FROM failures WHERE source = ?1 AND post IN (SELECT post FROM deliveries WHERE source = ?1 AND (post = ?2 OR root = ?2))`,
		} {
			if _, err := tx.ExecContext(ctx, query, source, root, destination); err != nil {
				return err
			}
		}
		var queued bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM inbox WHERE source = ? AND post = ? AND payload IS NOT NULL)`,
			source, key).Scan(&queued); err != nil {
			return err
		}
		if !queued {
			return errors.New("содержимое поста не сохранилось, его обработала версия perepost без повторной отправки: " +
				"дошлите недостающее сами и закройте доставку командой -resolve-delivery")
		}

		return nil
	})
}
