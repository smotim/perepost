package store

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
)

func TestPersistedAlbumKeepsItsPlace(t *testing.T) {
	db := testStore(t)
	for _, item := range []struct{ id, post string }{
		{"1", "message:1"}, {"2", "album:a"}, {"3", "album:a"}, {"4", "message:4"}, {"5", "album:a"}, {"3", "album:a"},
	} {
		enqueue(t, db, tgChannel, item.id, item.post, item.id)
	}
	for i, want := range [][]string{{"1"}, {"2", "3", "5"}, {"4"}} {
		if i == 1 {
			p, err := db.Next(t.Context(), tgChannel, time.Now(), []post.Key{maxChannel}, []post.Key{maxChannel})
			if err != nil || p.Found() {
				t.Fatalf("album should hold the next post back: %+v, %v", p, err)
			}
		}
		p := next(t, db, tgChannel, maxChannel)
		var got []string
		for _, payload := range p.Payloads {
			got = append(got, string(payload))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		complete(t, db, tgChannel, p)
	}
}

// A paused destination keeps its place in the queue while the others go on.
func TestPausedDestinationDoesNotHoldBackTheOthers(t *testing.T) {
	db := testStore(t)
	all := []post.Key{maxChannel, maxSecond}
	enqueue(t, db, tgChannel, "1", "message:1", "1")
	enqueue(t, db, tgChannel, "2", "message:2", "2")
	pick := func(ready ...post.Key) string {
		t.Helper()
		p, err := db.Next(t.Context(), tgChannel, time.Now(), all, ready)
		if err != nil {
			t.Fatal(err)
		}

		return p.Key
	}
	finish := func(key string, dst post.Key) {
		t.Helper()
		if err := (Delivery{Store: db, Source: tgChannel, Post: key, Destination: dst}).Finish(t.Context(), Done); err != nil {
			t.Fatal(err)
		}
	}
	finish("message:1", maxChannel)
	if got := pick(maxChannel); got != "message:2" {
		t.Fatalf("the ready destination should go on to the next post, got %q", got)
	}
	finish("message:2", maxChannel)
	if got := pick(maxChannel); got != "" {
		t.Fatalf("nothing is left for the ready destination, got %q", got)
	}
	if got := pick(all...); got != "message:1" {
		t.Fatalf("the resumed destination must start from the oldest post, got %q", got)
	}
	left, err := db.Unfinished(t.Context(), tgChannel, "message:1", all)
	if err != nil || !slices.Equal(left, []post.Key{maxSecond}) {
		t.Fatalf("unfinished %v, %v", left, err)
	}
}

// Channels number their messages alike.
func TestSameMessageOfAnotherChannelIsNotMixedUp(t *testing.T) {
	db := testStore(t)
	for _, source := range []post.Key{tgSecond, tgChannel} {
		for _, mid := range []string{"8", "9", "10"} {
			enqueue(t, db, source, mid, MessageKey(mid), source.String())
		}
	}
	// In the other channel the first of them has failed, the second is a copy made by perepost.
	finish(t, Delivery{Store: db, Source: tgSecond, Post: "message:8", Destination: maxChannel}, Failed)
	own := Delivery{Store: db, Source: maxChannel, Post: "message:m", Destination: tgSecond}
	if err := own.set(t.Context(), Done, []string{"9"}, nil); err != nil {
		t.Fatal(err)
	}
	if p, err := db.Next(t.Context(), tgChannel, time.Now(), []post.Key{maxChannel}, nil); err != nil || p.Found() {
		t.Fatalf("the destination is not ready: %+v, %v", p, err)
	}
	for _, want := range []struct {
		key   string
		state State
	}{{"message:8", Done}, {"message:9", Failed}, {"message:10", Done}} {
		p := next(t, db, tgChannel, maxChannel)
		if p.Key != want.key || len(p.Payloads) != 1 || string(p.Payloads[0]) != tgChannel.String() {
			t.Fatalf("got %+v, want %s", p, want.key)
		}
		finish(t, Delivery{Store: db, Source: tgChannel, Post: p.Key, Destination: maxChannel}, want.state)
		complete(t, db, tgChannel, p)
	}
	if kept := scan[string](t, db, `SELECT group_concat(post) FROM kept`); kept != "message:9" {
		t.Fatalf("kept the contents of %s", kept)
	}
	if n := scan[int](t, db, `SELECT count(*) FROM album_parts`); n != 0 {
		t.Fatalf("%d messages are saved as parts of albums", n)
	}
}

// A part can come while the others are being processed and after that.
func TestLaterPartsStayInTheQueue(t *testing.T) {
	db := testStore(t)
	parts := []string{"1", "2", "3"}
	enqueue(t, db, tgChannel, parts[0], "album:a", parts[0])
	for i, key := range []string{"album:a", "album:a#2", "album:a#3"} {
		p := next(t, db, tgChannel, maxChannel)
		if p.Key != key || len(p.Payloads) != 1 || string(p.Payloads[0]) != parts[i] {
			t.Fatalf("got %+v, want part %s as %s", p, parts[i], key)
		}
		if i+1 < len(parts) {
			enqueue(t, db, tgChannel, parts[i+1], "album:a", parts[i+1])
		}
		finish(t, Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxChannel}, Failed)
		complete(t, db, tgChannel, p)
		if kept := scan[string](t, db, `SELECT group_concat(CAST(payload AS TEXT), '') FROM kept`); kept != strings.Join(parts[:i+1], "") {
			t.Fatalf("kept %q after part %s", kept, parts[i])
		}
	}
}

// The worker takes the time and then waits for the database, where the parts of
// an album are being saved one by one.
func TestAlbumWaitsForThePartsRightBehind(t *testing.T) {
	db := testStore(t)
	now, to := time.Now(), []post.Key{maxChannel}
	for i, mid := range []string{"1", "2"} {
		received := now.Add(time.Duration(i+1) * 5 * time.Millisecond)
		if err := db.Enqueue(t.Context(), tgChannel, mid, "album:a", []byte(mid), received); err != nil {
			t.Fatal(err)
		}
		if p, err := db.Next(t.Context(), tgChannel, now, to, to); err != nil || p.Found() {
			t.Fatalf("part %s does not wait for the others: %+v, %v", mid, p, err)
		}
	}
	if p, err := db.Next(t.Context(), tgChannel, now.Add(2*AlbumWait), to, to); err != nil || len(p.Payloads) != 2 {
		t.Fatalf("the album is not whole: %+v, %v", p, err)
	}
}

// The first part comes while Next waits for the database, on a slow disk that
// can take longer than AlbumWait.
func TestAlbumThatComesWhileTheDatabaseIsBusyIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := testStore(t)
		busy, err := db.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		now, to := time.Now(), []post.Key{maxChannel}
		var p Pending
		var nextErr error
		var waiting sync.WaitGroup
		waiting.Go(func() { p, nextErr = db.Next(t.Context(), tgChannel, now, to, to) })
		time.Sleep(3 * AlbumWait)
		if _, err := busy.ExecContext(t.Context(), `INSERT INTO inbox(source, mid, post, payload, received) VALUES (?, '1', 'album:a', '1', ?)`,
			tgChannel.String(), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := busy.Close(); err != nil {
			t.Fatal(err)
		}
		waiting.Wait()
		if nextErr != nil || p.Found() {
			t.Fatalf("the album goes without the parts right behind the first one: %+v, %v", p, nextErr)
		}
	})
}

// With the clock set back the parts seem to come from the future.
func TestAlbumDoesNotWaitForTheClockToCatchUp(t *testing.T) {
	db := testStore(t)
	enqueue(t, db, tgChannel, "1", "album:a", "1")
	to := []post.Key{maxChannel}
	if p, err := db.Next(t.Context(), tgChannel, time.Now().Add(-time.Hour), to, to); err != nil || !p.Found() {
		t.Fatalf("the album waits for an hour: %+v, %v", p, err)
	}
}

func TestLatePartOfAnAttemptedAlbumIsAPostOfItsOwn(t *testing.T) {
	db := testStore(t)
	album, late := `{"message_id":1}`, `{"message_id":2}`
	freeze(t, db, tgSecond, "album:a", album, late) // another channel
	enqueue(t, db, tgChannel, "1", "album:a", album)
	freeze(t, db, tgChannel, "album:a", album)
	finish(t, Delivery{Store: db, Source: tgChannel, Post: "album:a", Destination: maxChannel}, Done)
	enqueue(t, db, tgChannel, "2", "album:a", late)
	all := []post.Key{maxChannel, maxSecond}
	p, err := db.Next(t.Context(), tgChannel, time.Now().Add(AlbumWait), all, all[:1])
	if err != nil || p.Key != "album:a#2" || len(p.Payloads) != 1 {
		t.Fatalf("the late part must not wait for the other destination of the album: %+v, %v", p, err)
	}
	if p := next(t, db, tgChannel, all...); p.Key != "album:a" || len(p.Payloads) != 1 || string(p.Payloads[0]) != album {
		t.Fatalf("the album changed: %+v", p)
	}
}

// The part is saved while Next is at work. In the album it would be lost for the
// destinations that have the album already.
func TestLatePartDoesNotSlipIntoTheAlbum(t *testing.T) {
	db := testStore(t)
	all := []post.Key{maxChannel, maxSecond}
	settle := func(p Pending) {
		for _, dst := range all {
			finish(t, Delivery{Store: db, Source: tgChannel, Post: p.Key, Destination: dst}, Done)
		}
		complete(t, db, tgChannel, p)
	}
	for i := range 20 { // which of the two gets into the database first is a matter of luck
		key, mid, late := AlbumKey(strconv.Itoa(i)), strconv.Itoa(2*i), strconv.Itoa(2*i+1)
		enqueue(t, db, tgChannel, mid, key, `{"message_id":`+mid+`}`)
		freeze(t, db, tgChannel, key, `{"message_id":`+mid+`}`)
		finish(t, Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxChannel}, Done)

		busy, err := db.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		waiting := db.db.Stats().WaitCount
		var p Pending
		var intakeErr error
		var both sync.WaitGroup
		both.Go(func() { p, err = db.Next(t.Context(), tgChannel, time.Now().Add(AlbumWait), all, all) })
		both.Go(func() {
			intakeErr = db.Enqueue(t.Context(), tgChannel, late, key, []byte(`{"message_id":`+late+`}`), time.Now().Add(-time.Hour))
		})
		for db.db.Stats().WaitCount < waiting+2 {
			time.Sleep(time.Millisecond)
		}
		_ = busy.Close()
		both.Wait()
		if err := errors.Join(err, intakeErr); err != nil {
			t.Fatal(err)
		}
		if p.Key != key || len(p.Payloads) != 1 {
			t.Fatalf("album %d: the late part has slipped into it: %+v", i, p)
		}
		settle(p)
		if p = next(t, db, tgChannel, all...); p.Key != key+"#"+late {
			t.Fatalf("album %d: the late part is lost: %+v", i, p)
		}
		settle(p)
	}
}

func TestEchoArrivingBeforePublishResponseIsSuppressed(t *testing.T) {
	db := testStore(t)
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	err := d.Send(t.Context(), []post.Message{{Copies: []post.CopyKind{post.CopyCaption, post.CopyMedia}}}, func(context.Context, post.Message) ([]string, error) {
		for _, id := range []string{"mid.first", "mid.second"} {
			enqueue(t, db, maxChannel, id, "message:"+id, id)
		}
		if p := next(t, db, maxChannel, tgChannel); p.Found() {
			t.Fatalf("a publication still in flight must hold back its echo: %+v", p)
		}

		return []string{"mid.first", "mid.second"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		p := next(t, db, maxChannel, tgChannel)
		if !p.Found() || len(p.Payloads) != 0 {
			t.Fatalf("expected an echo with no relay payload: %+v", p)
		}
		complete(t, db, maxChannel, p)
	}
}

func TestCompleteClearsCrashes(t *testing.T) {
	db := testStore(t)
	expect := func(key string, want int) {
		t.Helper()
		if count, err := db.Crashes(t.Context(), maxChannel, key); err != nil || count != want {
			t.Fatalf("%s: %d crashes, want %d, %v", key, count, want, err)
		}
	}
	enqueue(t, db, maxChannel, "m", "message:m", "m")
	for _, crash := range []struct {
		key  string
		want int
	}{{"message:m", 1}, {"message:m", 2}, {"message:n", 1}} {
		if count, err := db.RecordCrash(t.Context(), maxChannel, crash.key); err != nil || count != crash.want {
			t.Fatalf("got %d, want %+v, %v", count, crash, err)
		}
	}
	expect("message:m", 2)
	expect("message:n", 1)
	complete(t, db, maxChannel, next(t, db, maxChannel, tgChannel))
	expect("message:m", 0)
	expect("message:n", 1)
}
