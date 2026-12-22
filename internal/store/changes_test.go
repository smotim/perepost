package store

import (
	"encoding/json"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/post"
)

func freeze(t *testing.T, db *Store, source post.Key, key string, parts ...string) [][]byte {
	t.Helper()
	payloads := make([][]byte, len(parts))
	for i, part := range parts {
		payloads[i] = []byte(part)
	}
	payloads, err := db.FreezeAlbum(t.Context(), source, key, payloads)
	if err != nil {
		t.Fatal(err)
	}

	return payloads
}

func TestFreezeAlbumPreservesOriginalPartsAndNumericOrder(t *testing.T) {
	db := testStore(t)
	first, second := `{"message_id":10,"caption":"first version"}`, `{"message_id":2,"caption":"second"}`
	freeze(t, db, tgChannel, "album:a", first, second)
	payloads := freeze(t, db, tgChannel, "album:a", `{"message_id":10,"caption":"replacement"}`)
	if len(payloads) != 2 || string(payloads[0]) != second || string(payloads[1]) != first {
		t.Fatalf("album snapshot changed or reordered: %q", payloads)
	}
}

func TestReviseAlbumKeepsOtherPartsAndSeparatesLateFragments(t *testing.T) {
	db := testStore(t)
	foreign := `{"message_id":2,"caption":"other channel"}`
	freeze(t, db, tgSecond, "album:a", foreign)
	for _, album := range [][]string{
		{`{"message_id":10,"caption":"ten"}`, `{"message_id":2,"caption":"two"}`},
		{`{"message_id":3,"caption":"late"}`},
	} {
		for _, part := range album {
			var m struct {
				ID int `json:"message_id"`
			}
			if err := json.Unmarshal([]byte(part), &m); err != nil {
				t.Fatal(err)
			}
			enqueue(t, db, tgChannel, strconv.Itoa(m.ID), "album:a", part)
		}
		p := next(t, db, tgChannel, maxChannel)
		freeze(t, db, tgChannel, p.Key, album...)
		finish(t, Delivery{Store: db, Source: tgChannel, Post: p.Key, Destination: maxChannel}, Done)
		complete(t, db, tgChannel, p)
	}
	captions := func(payloads [][]byte) []string {
		t.Helper()
		var list []string
		for _, payload := range payloads {
			var part struct{ Caption string }
			if err := json.Unmarshal(payload, &part); err != nil {
				t.Fatal(err)
			}
			list = append(list, part.Caption)
		}

		return list
	}
	for _, update := range []struct {
		mid, root, message string
		want               []string
	}{
		{"2", "album:a", `{"message_id":2,"caption":"edited two"}`, []string{"edited two", "ten"}},
		{"10", "album:a", `{"message_id":10,"caption":"edited ten"}`, []string{"edited two", "edited ten"}},
		{"3", "album:a#3", `{"message_id":3,"caption":"edited late"}`, []string{"edited late"}},
		{"99", "album:a", `{"message_id":99,"caption":"unknown"}`, nil},
	} {
		event := Change{Group: "album:a", Mid: update.mid, Message: json.RawMessage(update.message)}
		if err := db.EnqueueChange(t.Context(), tgChannel, event); err != nil {
			t.Fatal(err)
		}
		p := next(t, db, tgChannel, maxChannel)
		if p.Root != update.root {
			t.Fatalf("revision %s belongs to %q, want %q", update.mid, p.Root, update.root)
		}
		payloads, err := db.ReviseAlbum(t.Context(), tgChannel, p.Root, *p.Change)
		if err != nil {
			t.Fatal(err)
		}
		if got := captions(payloads); !slices.Equal(got, update.want) {
			t.Fatalf("revision %s: captions=%q, want %q", update.mid, got, update.want)
		}
		complete(t, db, tgChannel, p)
	}
	// A destination that has not got the album yet starts from the original:
	// the published prefix must match, the edits follow.
	if got := captions(freeze(t, db, tgChannel, "album:a")); !slices.Equal(got, []string{"two", "ten"}) {
		t.Fatalf("the original changed: %q", got)
	}
	if payloads := freeze(t, db, tgSecond, "album:a"); len(payloads) != 1 || string(payloads[0]) != foreign {
		t.Fatalf("another channel changed: %q", payloads)
	}
}

// The posts of a channel wait in order, but a removal must be known before its
// turn: until then the removed post would be published.
func TestRemovalIsKnownBeforeItsTurn(t *testing.T) {
	db := testStore(t)
	change := func(kind, mid string) {
		t.Helper()
		if err := db.EnqueueChange(t.Context(), maxChannel, Change{Kind: kind, Mid: mid, Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(t, db, maxChannel, "removed", "message:removed", "post")
	change("message_edited", "removed")
	enqueue(t, db, maxChannel, "kept", "message:kept", "post")
	change("message_edited", "kept")
	change(ChangeRemoved, "removed")
	change(ChangeRemoved, "late") // MAX delivers a post again if its first delivery failed
	enqueue(t, db, maxChannel, "late", "message:late", "post")
	for _, want := range []struct {
		root          string // empty: the post itself
		key           string
		removed, last bool
	}{
		{key: "message:removed", removed: true},
		{root: "message:removed", removed: true},
		{key: "message:kept"},
		{root: "message:kept"},
		{root: "message:removed"}, // the removals have to be applied themselves
		{root: "message:late", last: true},
	} {
		p := next(t, db, maxChannel, tgChannel)
		if p.Root != want.root || p.Removed != want.removed || !p.IsChange() && p.Key != want.key {
			t.Fatalf("got %+v, want %+v", p, want)
		}
		complete(t, db, maxChannel, p)
		if more := next(t, db, maxChannel, tgChannel).Found(); more == want.last {
			t.Fatalf("after %+v the queue has more: %t", want, more)
		}
	}
}

func TestAlbumIsRemovedWithItsLastPart(t *testing.T) {
	db := testStore(t)
	for _, mid := range []string{"1", "2"} {
		enqueue(t, db, tgChannel, mid, "album:a", mid)
	}
	for i, mid := range []string{"1", "2"} {
		if err := db.EnqueueChange(t.Context(), tgChannel, Change{Kind: ChangeRemoved, Mid: mid, Group: "album:a", Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		if p := next(t, db, tgChannel, maxChannel); p.Key != "album:a" || p.Removed != (i == 1) {
			t.Fatalf("after %d removals: %+v", i+1, p)
		}
	}
}

func TestLatestReplacesOldEditsAndIgnoresOwnEchoes(t *testing.T) {
	db := testStore(t)
	d := Delivery{Store: db, Source: maxChannel, Post: "message:m", Destination: tgChannel}
	if err := d.set(t.Context(), Done, []string{"own"}, []post.CopyKind{post.CopyText}); err != nil {
		t.Fatal(err)
	}
	// Version 0.3 has applied this edit and has not saved its text.
	if err := db.exec(t.Context(), `INSERT INTO revisions(source, mid, stamp, seq) VALUES (?, 'old', 100, 0)`, tgChannel.String()); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct {
		event Change
		want  string // nothing to apply when empty
	}{
		{Change{Mid: "8", At: 100, Sequence: 2, Message: []byte(`"b"`)}, `"b"`},
		{Change{Mid: "8", At: 100, Sequence: 1, Message: []byte(`"a"`)}, `"b"`},
		{Change{Mid: "8", At: 99, Sequence: 3, Message: []byte(`"a"`)}, `"b"`},
		{Change{Mid: "8", At: 101, Kind: ChangeRemoved, Message: []byte(`"gone"`)}, `"gone"`},
		{Change{Mid: "8", At: 100, Sequence: 2, Message: []byte(`"b"`)}, `"b"`}, // for a channel that keeps the copy
		{Change{Mid: "8", At: 101, Message: []byte(`"c"`)}, `"c"`},
		{Change{Mid: "9", At: 1, Message: []byte(`"other"`)}, `"other"`},
		{Change{Mid: "own", At: 200, Message: []byte(`"echo"`)}, ""},
		{Change{Mid: "own", At: 200, Kind: ChangeRemoved, Message: []byte(`"echo"`)}, ""},
		{Change{Mid: "old", At: 99, Message: []byte(`"older"`)}, ""},
		{Change{Mid: "old", At: 101, Message: []byte(`"newer"`)}, `"newer"`},
	} {
		latest, err := db.Latest(t.Context(), tgChannel, step.event)
		if err != nil {
			t.Fatal(err)
		}
		if (latest == nil) != (step.want == "") || latest != nil && string(latest.Message) != step.want {
			t.Fatalf("step %d: %+v, want %q", i, latest, step.want)
		}
	}
}

// Edits queued by version 0.3 have keys that do not name the message. Prune
// takes their texts for forgotten ones.
func TestPruneDoesNotDisturbAnEditAtWork(t *testing.T) {
	db := testStore(t)
	done := make(chan struct{})
	var pruning sync.WaitGroup
	pruning.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				if _, err := db.Prune(t.Context(), time.Now().Add(-time.Hour)); err != nil {
					t.Error(err)

					return
				}
			}
		}
	})
	for i := range 500 {
		event := Change{Mid: strconv.Itoa(i), At: 1, Message: []byte(`"text"`)}
		if latest, err := db.Latest(t.Context(), tgChannel, event); err != nil || latest == nil {
			t.Errorf("edit %d: %+v, %v", i, latest, err)

			break
		}
	}
	close(done)
	pruning.Wait()
}
