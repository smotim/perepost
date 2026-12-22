// Package store keeps the queue, the delivery journal and the links between
// posts and their copies in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

// Store is open in one process at a time: the lock file guarantees it.
type Store struct {
	db   *sql.DB
	lock *os.File
}

// Failure is an error of the storage itself. Nothing may be published while
// the journal cannot be written, so it stops the service.
type Failure struct{ Err error }

func (f *Failure) Error() string { return "хранилище: " + f.Err.Error() }
func (f *Failure) Unwrap() error { return f.Err }

func failure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*Failure](err); ok {
		return err
	}

	return &Failure{err}
}

func Open(ctx context.Context, path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()

		return nil, fmt.Errorf("база уже используется другим процессом: %w", err)
	}
	// SQLite creates its side files using the permissions of the database.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		_ = lock.Close()

		return nil, err
	}
	_ = file.Close()
	// busy_timeout: an administrator may look into the database with sqlite3.
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		_ = lock.Close()

		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db, lock}
	if err := s.prepare(ctx); err != nil {
		s.Close()

		return nil, err
	}

	return s, nil
}

func (s *Store) prepare(ctx context.Context) error {
	if err := s.migrate(ctx); err != nil {
		return err
	}
	// The process died between a request and its response.
	if err := s.exec(ctx, `UPDATE deliveries SET state = 'uncertain', reported = 0 WHERE state = 'sending'`); err != nil {
		return err
	}
	// With nothing to write, a service on a full or read-only disk would report
	// a successful start and stop at the first post, over and over.
	_, err := s.SetNote(ctx, "opened", time.Now().UTC().Format(time.RFC3339Nano))

	return err
}

func (s *Store) Close() {
	_ = s.db.Close()
	_ = s.lock.Close()
}

// migrations are applied in order; PRAGMA user_version counts the applied ones.
// The first is the schema of databases created before versions existed, hence
// its IF NOT EXISTS. Released migrations never change: add a new one.
var migrations = []string{
	`
	CREATE TABLE IF NOT EXISTS inbox (
		source TEXT NOT NULL,
		mid TEXT NOT NULL,
		post TEXT NOT NULL,
		payload BLOB,
		received INTEGER NOT NULL,
		UNIQUE (source, mid)
	);
	CREATE INDEX IF NOT EXISTS inbox_pending ON inbox(source) WHERE payload IS NOT NULL;
	CREATE INDEX IF NOT EXISTS inbox_post ON inbox(source, post) WHERE payload IS NOT NULL;
	CREATE TABLE IF NOT EXISTS deliveries (
		source TEXT NOT NULL,
		post TEXT NOT NULL,
		destination TEXT NOT NULL,
		state TEXT NOT NULL,
		PRIMARY KEY (source, post, destination)
	);
	CREATE INDEX IF NOT EXISTS deliveries_blocked ON deliveries(destination)
		WHERE state IN ('sending', 'uncertain');
	CREATE TABLE IF NOT EXISTS delivery_plans (
		source TEXT NOT NULL,
		post TEXT NOT NULL,
		destination TEXT NOT NULL,
		fingerprint TEXT NOT NULL,
		PRIMARY KEY (source, post, destination)
	);
	CREATE TABLE IF NOT EXISTS published (
		channel TEXT NOT NULL,
		mid TEXT NOT NULL,
		PRIMARY KEY (channel, mid)
	);
	CREATE TABLE IF NOT EXISTS mirrors (
		source TEXT NOT NULL,
		post TEXT NOT NULL,
		destination TEXT NOT NULL,
		mid TEXT NOT NULL,
		kind TEXT NOT NULL,
		UNIQUE (destination, mid)
	);
	CREATE INDEX IF NOT EXISTS mirror_post ON mirrors(source, post, destination);
	CREATE TABLE IF NOT EXISTS album_parts (
		source TEXT NOT NULL,
		post TEXT NOT NULL,
		mid TEXT NOT NULL,
		payload BLOB NOT NULL,
		PRIMARY KEY (source, post, mid)
	);
	CREATE TABLE IF NOT EXISTS revisions (
		source TEXT NOT NULL,
		mid TEXT NOT NULL,
		stamp INTEGER NOT NULL,
		seq INTEGER NOT NULL,
		PRIMARY KEY (source, mid)
	);
	CREATE TABLE IF NOT EXISTS failures (
		source TEXT NOT NULL,
		post TEXT NOT NULL,
		count INTEGER NOT NULL,
		PRIMARY KEY (source, post)
	);`,
	// linked: the copy ends with a link to the original, edits must keep it.
	// reported: the admin knows what became of the delivery. What older versions
	// have left is reported already or too old to matter.
	// root: for an edit or a removal, the post whose copy it changes.
	// manual: the operator has published the missing parts, perepost does not
	// know which messages they are.
	// leaving: perepost is deleting this copy and may have managed to.
	// edited: the latest version of an album part; payload stays the original.
	// message: the latest version of an edited message.
	// removed: the author has removed the message.
	// kept: payloads of posts that were not delivered, for -redeliver.
	// routes: where the posts went after the last start.
	// alerts: messages that did not get through to the admin.
	`
	ALTER TABLE delivery_plans ADD COLUMN linked INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE deliveries ADD COLUMN reported INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE deliveries ADD COLUMN root TEXT;
	ALTER TABLE deliveries ADD COLUMN manual INTEGER NOT NULL DEFAULT 0;
	CREATE INDEX deliveries_root ON deliveries(source, root, destination) WHERE root IS NOT NULL;
	ALTER TABLE mirrors ADD COLUMN leaving INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE album_parts ADD COLUMN edited BLOB;
	ALTER TABLE revisions ADD COLUMN message BLOB;
	ALTER TABLE inbox ADD COLUMN removed INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE kept (
		source TEXT NOT NULL,
		mid TEXT NOT NULL,
		post TEXT NOT NULL,
		payload BLOB NOT NULL,
		PRIMARY KEY (source, mid)
	);
	CREATE INDEX kept_post ON kept(source, post);
	CREATE TABLE routes (source TEXT NOT NULL, destination TEXT NOT NULL, PRIMARY KEY (source, destination));
	CREATE TABLE notes (name TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE alerts (id INTEGER PRIMARY KEY, text TEXT NOT NULL, created INTEGER NOT NULL);`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("база создана более новой версией perepost (схема %d, эта версия знает %d)", version, len(migrations))
	}
	for ; version < len(migrations); version++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[version]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, version+1))

			return err
		})
		if err != nil {
			return fmt.Errorf("обновление схемы до версии %d: %w", version+1, err)
		}
	}

	return nil
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = fn(tx); err == nil {
		err = tx.Commit()
	}
	if errors.Is(err, sql.ErrTxDone) && ctx.Err() != nil {
		return ctx.Err() // rolled back by a shutdown: the storage is not broken
	}

	return err
}

// execAll runs the queries in turn, all with the same arguments.
func execAll(ctx context.Context, tx *sql.Tx, queries []string, args ...any) error {
	for _, query := range queries {
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	_, err := s.db.ExecContext(ctx, query, args...)

	return failure(err)
}

// saving is a context for what has already happened: it gets into the database
// even when ctx is cancelled by a shutdown.
func saving(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// Note returns a value saved with SetNote, or an empty string.
func (s *Store) Note(ctx context.Context, name string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM notes WHERE name = ?`, name).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}

	return value, failure(err)
}

// SetNote saves a value that has to survive a restart and reports whether it
// differs from the previous one.
func (s *Store) SetNote(ctx context.Context, name, value string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO notes(name, value) VALUES (?, ?)
		ON CONFLICT (name) DO UPDATE SET value = excluded.value WHERE value <> excluded.value
	`, name, value)
	if err != nil {
		return false, failure(err)
	}
	n, err := result.RowsAffected()

	return n > 0, failure(err)
}

// maxAlerts is how many undelivered messages to the admin are kept: a hundred
// is enough to understand what happened, the log has the rest.
const maxAlerts = 100

// SaveAlert keeps a message that did not get through to the admin.
func (s *Store) SaveAlert(ctx context.Context, text string) error {
	ctx, cancel := saving(ctx)
	defer cancel()

	return failure(s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO alerts(text, created) VALUES (?, ?)`, text, time.Now().UnixMilli()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM alerts WHERE id <= (SELECT max(id) FROM alerts) - ?`, maxAlerts)

		return err
	}))
}

// SavedAlert is a message to the admin that waits to be sent.
type SavedAlert struct {
	ID      int64
	Text    string
	Created time.Time
}

// SavedAlert returns the oldest saved message; the ID is 0 when there is none.
func (s *Store) SavedAlert(ctx context.Context) (SavedAlert, error) {
	var saved SavedAlert
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT id, text, created FROM alerts ORDER BY id LIMIT 1`).Scan(&saved.ID, &saved.Text, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return SavedAlert{}, nil
	}
	saved.Created = time.UnixMilli(created)

	return saved, failure(err)
}

// ForgetAlert removes a saved message that has got through.
func (s *Store) ForgetAlert(ctx context.Context, id int64) error {
	ctx, cancel := saving(ctx)
	defer cancel()

	return s.exec(ctx, `DELETE FROM alerts WHERE id = ?`, id)
}

// pruneBatch is how many posts are forgotten at once: the queue waits meanwhile.
const pruneBatch = 1000

// Prune forgets posts received before the cutoff together with their copies:
// their edits are not synchronized any more. Posts still in the queue and
// deliveries waiting for the operator stay.
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	if err := s.exec(ctx, `DELETE FROM alerts WHERE created < ?`, before.UnixMilli()); err != nil {
		return 0, err
	}
	var total int64
	for {
		removed, err := s.pruneSome(ctx, before)
		total += removed
		if err != nil {
			return total, failure(err)
		}
		if removed == 0 {
			break
		}
	}

	// An edit leaves its text here even when perepost has not seen the message.
	// It may still come, so the text stays as long as the edit is remembered.
	return total, s.exec(ctx, `
		DELETE FROM revisions
		WHERE NOT EXISTS (SELECT 1 FROM inbox WHERE inbox.source = revisions.source AND inbox.mid = revisions.mid)
		AND NOT EXISTS (
			SELECT 1 FROM inbox WHERE inbox.source = revisions.source
			AND inbox.mid > 'change:' || revisions.mid || ':' AND inbox.mid < 'change:' || revisions.mid || ';'
		)
	`)
}

func (s *Store) pruneSome(ctx context.Context, before time.Time) (removed int64, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			CREATE TEMP TABLE old AS
			SELECT source, post FROM inbox GROUP BY source, post
			HAVING max(received) < ? AND count(payload) = 0
			AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.source = inbox.source AND d.post = inbox.post AND d.state = 'uncertain')
			LIMIT ?
		`, before.UnixMilli(), pruneBatch); err != nil {
			return err
		}
		if err := execAll(ctx, tx, []string{
			// An echo can wait in the queue for as long as its channel is blocked.
			`DELETE FROM published WHERE (channel, mid) IN (SELECT destination, mid FROM mirrors WHERE (source, post) IN (SELECT source, post FROM old))
			AND NOT EXISTS (SELECT 1 FROM inbox WHERE inbox.source = published.channel AND inbox.mid = published.mid AND payload IS NOT NULL)`,
			`DELETE FROM mirrors WHERE (source, post) IN (SELECT source, post FROM old)`,
			`DELETE FROM deliveries WHERE (source, post) IN (SELECT source, post FROM old)`,
			`DELETE FROM delivery_plans WHERE (source, post) IN (SELECT source, post FROM old)`,
			`DELETE FROM album_parts WHERE (source, post) IN (SELECT source, post FROM old)`,
			`DELETE FROM kept WHERE (source, post) IN (SELECT source, post FROM old)`,
		}); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM inbox WHERE (source, post) IN (SELECT source, post FROM old)`)
		if err != nil {
			return err
		}
		if removed, err = result.RowsAffected(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DROP TABLE old`)

		return err
	})

	return removed, err
}
