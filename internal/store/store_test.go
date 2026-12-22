package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/post"
)

var (
	tgChannel  = post.Key{Platform: post.Telegram, ID: -100}
	tgSecond   = post.Key{Platform: post.Telegram, ID: -200}
	maxChannel = post.Key{Platform: post.MAX, ID: -42}
	maxSecond  = post.Key{Platform: post.MAX, ID: -43}
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	return db
}

func testStore(t *testing.T) *Store {
	t.Helper()

	return open(t, filepath.Join(t.TempDir(), "queue.sqlite"))
}

func enqueue(t *testing.T, db *Store, source post.Key, mid, key, payload string) {
	t.Helper()
	if err := db.Enqueue(t.Context(), source, mid, key, []byte(payload), time.Now()); err != nil {
		t.Fatal(err)
	}
}

// next returns the first queued post as if everything about it were settled in time.
func next(t *testing.T, db *Store, source post.Key, to ...post.Key) Pending {
	t.Helper()
	p, err := db.Next(t.Context(), source, time.Now().Add(AlbumWait), to, to)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func complete(t *testing.T, db *Store, source post.Key, p Pending) {
	t.Helper()
	if err := db.Complete(t.Context(), source, p); err != nil {
		t.Fatal(err)
	}
}

func finish(t *testing.T, d Delivery, state State) {
	t.Helper()
	if err := d.Finish(t.Context(), state); err != nil {
		t.Fatal(err)
	}
}

// expectUnreported checks what the admin still has to be told about.
func expectUnreported(t *testing.T, db *Store, state State, want ...Delivery) {
	t.Helper()
	list, err := db.Unreported(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(list, want) {
		t.Fatalf("unreported %v, want %v", list, want)
	}
}

func scan[T any](t *testing.T, db *Store, query string, args ...any) T {
	t.Helper()
	var value T
	if err := db.db.QueryRowContext(t.Context(), query, args...).Scan(&value); err != nil {
		t.Fatal(err)
	}

	return value
}

func TestSetNoteReportsOnlyNewValues(t *testing.T) {
	db := testStore(t)
	if value, err := db.Note(t.Context(), "startup"); err != nil || value != "" {
		t.Fatalf("a note nobody wrote: %q, %v", value, err)
	}
	for i, step := range []struct {
		value string
		want  bool
	}{{"broken", true}, {"broken", false}, {"other", true}, {"", true}, {"broken", true}} {
		if changed, err := db.SetNote(t.Context(), "startup", step.value); err != nil || changed != step.want {
			t.Fatalf("step %d: changed=%t, %v", i, changed, err)
		}
		if value, err := db.Note(t.Context(), "startup"); err != nil || value != step.value {
			t.Fatalf("step %d: saved %q, %v", i, value, err)
		}
	}
}

func TestSavedAlertsWaitInOrder(t *testing.T) {
	db := testStore(t)
	stopping, cancel := context.WithCancel(t.Context())
	cancel() // the usual reason for an alert not to get through
	for i := range maxAlerts + 2 {
		if err := db.SaveAlert(stopping, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxAlerts {
		saved, err := db.SavedAlert(t.Context())
		if err != nil || saved.Text != fmt.Sprint(i+2) || time.Since(saved.Created).Abs() > time.Minute {
			t.Fatalf("alert %d: %+v, %v", i, saved, err)
		}
		if err := db.ForgetAlert(t.Context(), saved.ID); err != nil {
			t.Fatal(err)
		}
	}
	if saved, err := db.SavedAlert(t.Context()); err != nil || saved != (SavedAlert{}) {
		t.Fatalf("one more alert: %+v, %v", saved, err)
	}
}

func TestPruneForgetsOnlyOldSettledPosts(t *testing.T) {
	db := testStore(t)
	ctx := t.Context()
	old, now := time.Now().Add(-200*24*time.Hour), time.Now()
	for _, item := range []struct {
		mid      string
		received time.Time
		state    State // empty: still in the queue
	}{
		{"old", old, Done}, {"echoed", old, Done}, {"unknown", old, Uncertain}, {"queued", old, untouched}, {"recent", now, Done},
	} {
		key := MessageKey(item.mid)
		if err := db.Enqueue(ctx, tgChannel, item.mid, key, []byte("payload"), item.received); err != nil {
			t.Fatal(err)
		}
		// Everything perepost can save about a post.
		freeze(t, db, tgChannel, key, fmt.Sprintf(`{"message_id":%q}`, item.mid))
		if _, err := db.Latest(ctx, tgChannel, Change{Mid: item.mid, Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.exec(ctx, `INSERT INTO kept SELECT source, mid, post, payload FROM inbox WHERE mid = ?`, item.mid); err != nil {
			t.Fatal(err)
		}
		if item.state == untouched {
			continue
		}
		d := Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxChannel}
		if err := d.Plan(ctx, text(item.mid), false); err != nil {
			t.Fatal(err)
		}
		if err := d.set(ctx, item.state, []string{"copy." + item.mid}, []post.CopyKind{post.CopyText}); err != nil {
			t.Fatal(err)
		}
		if err := db.exec(ctx, `UPDATE inbox SET payload = NULL WHERE mid = ?`, item.mid); err != nil {
			t.Fatal(err)
		}
	}
	// Its channel is blocked by an unknown outcome, so the echo has not been
	// processed. The other one has, but there is a message with the same number
	// in the queue of another channel.
	enqueue(t, db, maxChannel, "copy.echoed", "message:copy.echoed", "echo")
	if err := db.Enqueue(ctx, maxChannel, "copy.old", "message:copy.old", nil, now); err != nil {
		t.Fatal(err)
	}
	enqueue(t, db, tgSecond, "copy.old", "message:copy.old", "post")
	foreign := Delivery{Store: db, Source: tgSecond, Post: "message:old", Destination: maxChannel}
	if err := foreign.set(ctx, Uncertain, nil, nil); err != nil {
		t.Fatal(err)
	}
	// Edits of messages perepost has not seen. The queue remembers only one of
	// them, whose message may still come. The same number in another channel is
	// another message.
	for _, edit := range []struct {
		source post.Key
		mid    string
	}{{tgSecond, "recent"}, {tgSecond, "coming"}, {maxChannel, "coming"}} {
		if _, err := db.Latest(ctx, edit.source, Change{Mid: edit.mid, Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.EnqueueChange(ctx, tgSecond, Change{Mid: "coming", Message: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.exec(ctx, `INSERT INTO alerts(text, created) VALUES ('old', ?), ('recent', ?)`, old.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{2, 0} {
		if removed, err := db.Prune(ctx, now.Add(-180*24*time.Hour)); err != nil || removed != want {
			t.Fatalf("removed %d, want %d: %v", removed, want, err)
		}
	}
	for table, want := range map[string]int{
		"inbox": 7, "deliveries": 3, "delivery_plans": 2, "mirrors": 2, "published": 3,
		"album_parts": 3, "revisions": 4, "kept": 3, "alerts": 1,
	} {
		if count := scan[int](t, db, `SELECT count(*) FROM `+table); count != want {
			t.Errorf("%s: %d rows, want %d", table, count, want)
		}
	}
	for id, want := range map[string]int{"copy.old": 0, "copy.echoed": 1} {
		if count := scan[int](t, db, `SELECT count(*) FROM published WHERE mid = ?`, id); count != want {
			t.Errorf("%s: %d rows, want %d", id, count, want)
		}
	}
}

func TestPruneWorksInBatches(t *testing.T) {
	db := testStore(t)
	const posts = 2*pruneBatch + 1
	if _, err := db.db.ExecContext(t.Context(), `
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO inbox(source, mid, post, received) SELECT 'telegram:-100', i, 'message:' || i, i FROM n
	`, posts); err != nil {
		t.Fatal(err)
	}
	if removed, err := db.Prune(t.Context(), time.Now()); err != nil || removed != posts {
		t.Fatalf("removed %d of %d: %v", removed, posts, err)
	}
}

// Databases created before schema versions have user_version 0 and all tables.
func TestOpenUpgradesADatabaseWithoutASchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(t.Context(), migrations[0]+`
		INSERT INTO inbox VALUES ('telegram:-100', '9', 'message:9', 'queued', 1);
		INSERT INTO deliveries VALUES ('telegram:-100', 'message:7', 'max:-42', 'uncertain');
		INSERT INTO deliveries VALUES ('telegram:-100', 'message:8', 'max:-42', 'sending');
		INSERT INTO deliveries VALUES ('telegram:-100', 'message:6', 'max:-42', 'failed');
		INSERT INTO delivery_plans VALUES ('telegram:-100', 'message:7', 'max:-42', 'fingerprint');
		INSERT INTO mirrors VALUES ('telegram:-100', 'message:7', 'max:-42', 'mid.7', 'text');
	`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := open(t, path)
	if version := scan[int](t, db, `PRAGMA user_version`); version != len(migrations) {
		t.Fatalf("schema version %d", version)
	}
	if p := next(t, db, tgChannel, maxChannel); string(p.Payloads[0]) != "queued" {
		t.Fatalf("queue lost: %+v", p)
	}
	d := Delivery{Store: db, Source: tgChannel, Post: "message:7", Destination: maxChannel}
	if copies, err := d.Copies(t.Context()); err != nil || len(copies) != 1 {
		t.Fatalf("copies lost: %v, %v", copies, err)
	}
	// Only the publication interrupted just now is news.
	expectUnreported(t, db, Uncertain, Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel})
	expectUnreported(t, db, Failed)
	db.Close()
	db = open(t, path) // an up-to-date database opens without changes
	if version := scan[int](t, db, `PRAGMA user_version`); version != len(migrations) {
		t.Fatalf("schema version %d", version)
	}
}

// A full disk lets the service open the database and read it. The first post
// would stop it again after every restart.
func TestOpenFailsWhenNothingCanBeWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	db := open(t, path)
	if err := db.exec(t.Context(), `CREATE TRIGGER full BEFORE INSERT ON notes BEGIN SELECT RAISE(FAIL, 'disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "disk is full") {
		t.Fatalf("got %v", err)
	}
}

// The time to finish can run out in the middle of a transaction.
func TestInterruptedTransactionIsNotABrokenStorage(t *testing.T) {
	db := testStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	err := db.tx(ctx, func(tx *sql.Tx) error {
		cancel()
		for {
			if _, err := tx.ExecContext(t.Context(), `SELECT 1`); err != nil {
				return err
			}
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}

	ctx, cancel = context.WithCancel(t.Context())
	broken := errors.New("disk is full")
	err = db.tx(ctx, func(*sql.Tx) error {
		cancel()

		return broken
	})
	if !errors.Is(err, broken) {
		t.Fatalf("the shutdown hides a broken storage: %v", err)
	}
}

func TestFailedUpgradeLeavesTheDatabaseAsItWas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	// The last statement of the upgrade is going to fail.
	if _, err := raw.ExecContext(t.Context(), migrations[0]+`CREATE TABLE alerts (id INTEGER); PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "обновление схемы до версии 2") {
		t.Fatalf("got %v", err)
	}
	var version, columns int
	if err := raw.QueryRowContext(t.Context(), `SELECT user_version, (SELECT count(*) FROM pragma_table_info('deliveries')) FROM pragma_user_version`).
		Scan(&version, &columns); err != nil || version != 1 || columns != 4 {
		t.Fatalf("version %d, %d columns, %v", version, columns, err)
	}
}

func TestOpenRefusesANewerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	db := open(t, path)
	if _, err := db.db.ExecContext(t.Context(), `PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(t.Context(), path); err == nil || !strings.Contains(err.Error(), "более новой версией") {
		t.Fatalf("got %v", err)
	}
}

func TestOpenRefusesADatabaseInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	open(t, path)
	if _, err := Open(t.Context(), path); err == nil {
		t.Fatal("two processes must not share the queue")
	}
}
