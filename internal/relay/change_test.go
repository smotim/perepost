package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

const edited = "edited"

func TestEditLaysTheTextOverTheCopies(t *testing.T) {
	b := newBench(t)
	b.limit = 3
	b.post(t, note{ID: 1, Text: "abc"})
	b.change(t, edited, note{ID: 1, Text: "abcdefgh"}, 1)
	b.change(t, edited, note{ID: 1, Text: "xy"}, 2)
	b.change(t, edited, note{ID: 1, Text: "old"}, 1)
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc",
		"edit copy.1 abc", "send max:-42 def", "send max:-42 gh",
		"edit copy.1 xy", "delete copy.2", "delete copy.3",
		"edit copy.1 xy") // an edit that is late does not bring its old text back
}

func TestChangesReachOnlyDestinationsThatWantThem(t *testing.T) {
	b := newBench(t, first, second)
	b.src.To[1].Sync = post.Sync{Edits: true}
	b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
	b.change(t, edited, note{ID: 1, Text: "new"}, 1)
	b.mustDrain(t)
	b.change(t, store.ChangeRemoved, note{ID: 1}, 2)
	b.mustDrain(t)
	b.expect(t, "send max:-42 post+a", "send max:-43 post+a", "edit copy.1 new", "edit copy.2 new", "delete copy.1")
	if sync := b.src.Sync(); sync != both {
		t.Fatalf("the source must receive what any destination needs: %+v", sync)
	}
}

// The author has removed the post before its turn came. Only the channel that
// keeps the copies of removed posts gets it.
func TestPostRemovedWhileItWaitedIsNotPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		b.src.To[1].Sync = post.Sync{Edits: true}
		var up atomic.Bool
		b.send = func(post.Key, string) error {
			if up.Load() {
				return nil
			}

			return post.Unsent(errDown)
		}
		b.check = func(context.Context, post.Channel) error { return b.send(first, "") }
		b.post(t, note{ID: 1, Text: "secret"})
		b.change(t, edited, note{ID: 1, Text: "still secret"}, 1)
		b.start(t)
		time.Sleep(time.Minute)
		b.change(t, store.ChangeRemoved, note{ID: 1}, 2)
		b.post(t, note{ID: 2, Text: "next"})
		time.Sleep(time.Minute)
		b.expect(t)

		up.Store(true)
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-43 secret", "edit copy.1 still secret", "send max:-42 next", "send max:-43 next")
		b.expectAlerts(t, "приостановлена", "приостановлена", "возобновлена", "возобновлена")
	})
}

// The operator has not found the post in the channel and sends it again. In
// the meantime its author has removed it.
func TestRemovedPostWithAnUnknownOutcomeIsNotPublishedAgain(t *testing.T) {
	b := newBench(t)
	b.send = func(post.Key, string) error { return errors.New("response lost") }
	b.post(t, note{ID: 1, Text: "secret"})
	b.mustDrain(t)
	b.change(t, store.ChangeRemoved, note{ID: 1}, 1)
	b.mustDrain(t)
	b.expectAlerts(t, "response lost", "могли остаться другие")

	b.send = nil
	b.redeliver(t, b.alerted()[0])
	b.mustDrain(t)
	b.expect(t)
	if key := b.queued(t); key != "" {
		t.Fatalf("still in the queue: %s", key)
	}
}

// Edits can be repeated safely, so even a lost response is not the end.
func TestEditIsRepeatedAfterATemporaryFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		start := time.Now()
		b.edit = func(string) error {
			if time.Since(start) < time.Minute {
				return errors.New("response lost")
			}

			return nil
		}
		b.post(t, note{ID: 1, Text: "post"})
		b.change(t, edited, note{ID: 1, Text: "new"}, 1)
		b.start(t)
		time.Sleep(10 * time.Minute)
		b.expect(t, "send max:-42 post", "edit copy.1 new")
	})
}

func TestRejectedEditIsReportedAndCanBeRepeated(t *testing.T) {
	b := newBench(t)
	b.edit = func(string) error { return &post.Rejection{Message: "message can't be edited"} }
	b.post(t, note{ID: 1, Text: "post"})
	b.change(t, edited, note{ID: 1, Text: "new"}, 1)
	b.post(t, note{ID: 2, Text: "next"})
	b.mustDrain(t)
	b.expect(t, "send max:-42 post", "send max:-42 next")
	b.expectAlerts(t, "message can't be edited")

	b.edit = nil
	b.redeliver(t, b.alerted()[0])
	b.mustDrain(t)
	b.expect(t, "send max:-42 post", "send max:-42 next", "edit copy.1 new")
}

// A longer revision must not recreate a copy the channel's admin removed.
func TestEditingAMissingCopyDoesNotRepublishOrAlert(t *testing.T) {
	for _, media := range [][]string{nil, {"a"}} {
		b := newBench(t)
		b.limit = 3
		b.edit = func(string) error { return post.ErrCopyMissing }
		b.post(t, note{ID: 1, Text: "abc", Media: media})
		b.change(t, edited, note{ID: 1, Text: "abcdefgh"}, 1)
		b.change(t, edited, note{ID: 1, Text: "abcdefghijk"}, 2)
		b.mustDrain(t)
		if got, edits := b.history(), b.count("edit"); len(got) != 1 || edits != 2 {
			t.Fatalf("published %q, %d edits", got, edits)
		}
		b.expectAlerts(t)
	}
}

func TestEditOfAnUnknownPostIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.enqueue(t, "album:a", note{ID: 1, Text: "album"})
		time.Sleep(store.AlbumWait)
		b.change(t, edited, note{ID: 2, Text: "historical"}, 1)
		b.changeIn(t, "album:b", edited, note{ID: 3, Text: "historical"}, 1)
		b.changeIn(t, "album:a", edited, note{ID: 4, Text: "a part that has never come"}, 1)
		b.mustDrain(t)
		b.expect(t, "send max:-42 album")
		b.expectAlerts(t)
	})
}

// MAX repeats the updates it could not deliver, so a post can come after its
// own edits, and more than once.
func TestEditsMayComeBeforeThePost(t *testing.T) {
	for _, handled := range []bool{false, true} { // before the post has come
		b := newBench(t)
		b.change(t, edited, note{ID: 1, Text: "new"}, 2)
		b.change(t, edited, note{ID: 1, Text: "newer"}, 3)
		b.change(t, edited, note{ID: 20, Text: "historical"}, 1)
		if handled {
			b.mustDrain(t)
		}
		b.post(t, note{ID: 1, Text: "old"})
		b.post(t, note{ID: 2, Text: "in order"})
		b.change(t, edited, note{ID: 2, Text: "edited"}, 4)
		b.mustDrain(t)
		b.post(t, note{ID: 1, Text: "old"})
		b.post(t, note{ID: 2, Text: "in order"})
		b.mustDrain(t)
		b.expect(t, "send max:-42 old", "edit copy.1 newer", "send max:-42 in order", "edit copy.2 edited")
		b.expectAlerts(t)
	}
}

func TestEditMayComeBeforeTheAlbum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.changeIn(t, "album:a", edited, note{ID: 1, Text: "new"}, 1)
		b.enqueue(t, "album:a", note{ID: 1, Text: "old"})
		b.enqueue(t, "album:a", note{ID: 2, Text: "two"})
		time.Sleep(store.AlbumWait)
		b.mustDrain(t)
		b.expect(t, "send max:-42 old two", "edit copy.1 new two")
	})
}

// The channel is a destination too: perepost has edited its own copy there.
func TestEchoOfAnOwnEditIsIgnored(t *testing.T) {
	b := newBench(t)
	own := store.Delivery{Store: b.db, Source: first, Post: "message:m", Destination: origin}
	err := own.Send(t.Context(), asMessages([]string{"copy"}), func(context.Context, post.Message) ([]string, error) {
		return []string{"1"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b.change(t, edited, note{ID: 1, Text: "new"}, 1)
	b.change(t, store.ChangeRemoved, note{ID: 1}, 2)
	b.mustDrain(t)
	b.expect(t)
	b.expectAlerts(t)
	if key := b.queued(t); key != "" {
		t.Fatalf("still in the queue: %s", key)
	}
}

func TestInterruptedEditAppendsOnlyItsMissingTail(t *testing.T) {
	b := newBench(t)
	b.limit = 3
	b.post(t, note{ID: 1, Text: "abc"})
	b.change(t, edited, note{ID: 1, Text: "abcdefghi"}, 1)
	b.send = func(_ post.Key, text string) error {
		if text == "ghi" {
			return post.Unsent(errDown)
		}

		return nil
	}
	b.mustDrain(t)
	b.send = nil
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "edit copy.1 abc", "send max:-42 def", "edit copy.1 abc", "edit copy.2 def", "send max:-42 ghi")
}

// An edit has tried to delete two extra parts and has given up without knowing
// what became of the first one. The next edit must not take the gap for a part
// the channel's admin has removed.
func TestEditAfterAnInterruptedRemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		gone bool
		want []string
	}{
		"the part is gone":        {true, []string{"edit copy.1 xyz", "edit copy.1 xyz", "edit copy.3 uvw", "send max:-42 rst"}},
		"the part is still there": {false, []string{"edit copy.1 xyz", "edit copy.2 uvw", "edit copy.3 rst"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			b.limit = 3
			removed := map[string]bool{}
			b.edit = func(id string) error {
				if removed[id] {
					return post.ErrCopyMissing
				}

				return nil
			}
			b.remove = func(id string) error {
				removed[id] = tc.gone
				panic("killed")
			}
			b.post(t, note{ID: 1, Text: "abcdefghi"})
			b.change(t, edited, note{ID: 1, Text: "new"}, 1)
			for range maxCrashes {
				if err := b.drain(t); err == nil {
					t.Fatal("the removal has not killed the service")
				}
			}
			b.mustDrain(t)
			b.expectAlerts(t, "пост пропущен")

			b.remove = nil
			before := b.history()
			b.change(t, edited, note{ID: 1, Text: "xyzuvwrst"}, 2)
			b.mustDrain(t)
			b.expect(t, append(before, tc.want...)...)

			// Now the admin does remove a part.
			removed["copy.2"], removed["copy.3"] = true, true
			before = b.history()
			b.change(t, edited, note{ID: 1, Text: "123456789"}, 3)
			b.mustDrain(t)
			b.expect(t, append(before, "edit copy.1 123")...)
		})
	}
}

func TestPartialEditDoesNotOverwriteThePost(t *testing.T) {
	broken := json.RawMessage(`{"message_id":1,"text":"incomplete","media":"unexpected"}`)
	for _, key := range []string{"message:1", "album:a"} {
		t.Run(key, func(t *testing.T) {
			b := newBench(t)
			original := note{ID: 1, Text: "original"}.json()
			if err := b.db.Enqueue(t.Context(), origin, "1", key, original, time.Now().Add(-store.AlbumWait)); err != nil {
				t.Fatal(err)
			}
			if err := b.db.EnqueueChange(t.Context(), origin, store.Change{Kind: edited, Mid: "1", Group: key, At: 1, Message: broken}); err != nil {
				t.Fatal(err)
			}
			b.mustDrain(t)
			b.expect(t, "send max:-42 original")
			b.expectAlerts(t, "правка разобрана не полностью")
			b.redeliver(t, b.alerted()[0]) // a newer version may understand it
			if key != "album:a" {
				return
			}
			event := store.Change{Group: key, Mid: "1", Message: original}
			if payloads, err := b.db.ReviseAlbum(t.Context(), origin, key, event); err != nil || len(payloads) != 1 {
				t.Fatalf("a partial edit must not break the saved album: %q, %v", payloads, err)
			}
		})
	}
}

func TestEditOfALateAlbumPartTouchesOnlyItsOwnCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		for i, text := range []string{"album", "late"} {
			b.enqueue(t, "album:a", note{ID: i + 1, Text: text})
			time.Sleep(store.AlbumWait)
			b.mustDrain(t)
		}
		b.changeIn(t, "album:a", edited, note{ID: 2, Text: "edited late"}, 1)
		b.mustDrain(t)
		b.expect(t, "send max:-42 album", "send max:-42 late", "edit copy.2 edited late")
	})
}

// The first part is published, the second is not: laid over such a copy an
// edit would mix two revisions, and a redelivery would take the appended part
// for the missing one.
func TestEditOfAnIncompleteCopyFollowsItsRedelivery(t *testing.T) {
	for name, failure := range map[string]error{"rejected": &post.Rejection{Message: "400"}, "unknown": errors.New("502")} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			b.limit = 3
			b.send = func(_ post.Key, text string) error {
				if text == "def" {
					return failure
				}

				return nil
			}
			b.post(t, note{ID: 1, Text: "abcdef"})
			b.change(t, edited, note{ID: 1, Text: "new"}, 1)
			b.change(t, edited, note{ID: 1, Text: "newest"}, 2)
			b.mustDrain(t)
			b.mustDrain(t) // the pause after an unknown outcome is over
			b.expect(t, "send max:-42 abc")
			b.expectAlerts(t, failure.Error(), "-redeliver", "-redeliver")
			for _, alert := range b.alerted() { // whichever the admin follows
				if key := named(t, alert, "post"); key != "message:1" {
					t.Fatalf("%s is not what has to be repeated: %q", key, alert)
				}
			}

			b.send = nil
			b.redeliver(t, b.alerted()[2])
			b.mustDrain(t)
			latest := []string{"edit copy.1 new", "edit copy.2 est"} // brought by each of the two edits
			b.expect(t, slices.Concat([]string{"send max:-42 abc", "send max:-42 def"}, latest, latest)...)
		})
	}
}

// The post is fine, but an edit may or may not have added a part to it.
func TestEditFollowsTheUnfinishedOneBeforeIt(t *testing.T) {
	b := newBench(t)
	b.limit = 3
	b.send = func(_ post.Key, text string) error {
		if text == "def" {
			return errors.New("response lost")
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "abc"})
	b.change(t, edited, note{ID: 1, Text: "abcdef"}, 1)
	b.mustDrain(t)
	b.change(t, edited, note{ID: 1, Text: "abcxyz"}, 2)
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "edit copy.1 abc")
	b.expectAlerts(t, "response lost", "неизвестно, вышла ли копия целиком")
	if lost, refused := named(t, b.alerted()[0], "post"), named(t, b.alerted()[1], "post"); lost != refused {
		t.Fatalf("the alert names %s, the unfinished edit is %s", refused, lost)
	}

	b.send = nil
	b.redeliver(t, b.alerted()[1])
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "edit copy.1 abc", "edit copy.1 abc", "send max:-42 xyz", "edit copy.1 abc", "edit copy.2 xyz")
}

// Version 0.3 did not save which post an edit belonged to. After an upgrade a
// part added by such an edit may be in the channel already.
func TestPartIsNotAddedWhileAnOldEditIsUnknown(t *testing.T) {
	b := newBench(t)
	b.limit = 3
	b.post(t, note{ID: 1, Text: "abc"})
	b.mustDrain(t)
	b.lose(t, "change:old")
	b.change(t, edited, note{ID: 1, Text: "xyz"}, 1)
	b.change(t, edited, note{ID: 1, Text: "abcdef"}, 2)
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "edit copy.1 xyz")
	b.expectAlerts(t, "post=change:old destination=max:-42): неизвестно, вышла ли копия целиком")
}

// The operator has found the part in the channel or has posted it by hand.
// perepost does not know which message it is and must not append it again.
func TestCopyCompletedByHandIsNotEdited(t *testing.T) {
	for _, tc := range []struct{ name, original, longer string }{
		{"part of the post", "abcdef", ""},
		{"part added by an edit", "abc", "abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBench(t)
			b.limit = 3
			b.send = func(_ post.Key, text string) error {
				if text == "def" {
					return errors.New("response lost")
				}

				return nil
			}
			b.post(t, note{ID: 1, Text: tc.original})
			if tc.longer != "" {
				b.change(t, edited, note{ID: 1, Text: tc.longer}, 1)
			}
			b.mustDrain(t)
			b.send = nil
			b.resolve(t, b.alerted()[0], "manual")
			before := b.history()
			b.change(t, edited, note{ID: 1, Text: "abcxyz"}, 2)
			b.mustDrain(t)
			b.change(t, store.ChangeRemoved, note{ID: 1}, 3)
			b.mustDrain(t)
			b.expect(t, append(before, "delete copy.1")...)
			b.expectAlerts(t, "response lost", "доставку закрыли вручную", "могли остаться другие")
		})
	}
}

// The platform refuses to delete one part. The others still go away, and the
// admin can repeat the removal when the reason is gone.
func TestRemovalGoesOnPastAPartThatStays(t *testing.T) {
	b := newBench(t)
	b.limit = 3
	b.remove = func(id string) error {
		if id == "copy.1" {
			return &post.Rejection{Message: "message can't be deleted"}
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "abcdef"})
	b.mustDrain(t)
	b.change(t, store.ChangeRemoved, note{ID: 1}, 1)
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "send max:-42 def", "delete copy.2")
	b.expectAlerts(t, "message can't be deleted")

	b.remove = nil
	b.redeliver(t, b.alerted()[0])
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "send max:-42 def", "delete copy.2", "delete copy.1")
}

// The author has removed a post that did not get through. A redelivery must
// not bring back the post or its refused edit, except where copies outlive the
// originals.
func TestRemovedPostIsNotRedelivered(t *testing.T) {
	b := newBench(t, first, second)
	b.limit = 3
	b.src.To[1].Sync = post.Sync{}
	b.send = func(_ post.Key, text string) error {
		if text == "def" {
			return &post.Rejection{Message: "400"}
		}

		return nil
	}
	original := b.post(t, note{ID: 1, Text: "abcdef"})
	b.mustDrain(t)
	b.change(t, edited, note{ID: 1, Text: "new"}, 1)
	refused := b.queued(t)
	b.mustDrain(t)
	b.change(t, store.ChangeRemoved, note{ID: 1}, 2)
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "send max:-43 abc", "delete copy.1")
	b.expectAlerts(t, "400", "-redeliver")

	b.send = nil
	for _, key := range []string{original, refused} {
		err := b.db.Redeliver(t.Context(), origin.String(), key, first.String())
		if err == nil || !strings.Contains(err.Error(), "оригинал удалён") {
			t.Fatalf("%s: got %v", key, err)
		}
	}
	if err := b.db.Redeliver(t.Context(), origin.String(), original, second.String()); err != nil {
		t.Fatal(err)
	}
	b.mustDrain(t)
	b.expect(t, "send max:-42 abc", "send max:-43 abc", "delete copy.1", "send max:-43 def")
}

// The first channel repeats removals, the second keeps its copies. An edit is
// half done in the second one when the author removes the post.
func TestEditIsFinishedWhereCopiesOutliveTheOriginals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		b.relay.tick = time.Second
		b.limit = 3
		b.src.To[1].Sync = post.Sync{Edits: true}
		start := time.Now()
		b.edit = func(id string) error {
			if id == "copy.4" && time.Since(start) < time.Minute {
				return errors.New("response lost")
			}

			return nil
		}
		b.post(t, note{ID: 1, Text: "abcdef"})
		b.change(t, edited, note{ID: 1, Text: "uvwxyz"}, 1)
		b.start(t)
		time.Sleep(2 * time.Second)
		b.change(t, store.ChangeRemoved, note{ID: 1}, 2)
		time.Sleep(2 * time.Second)
		b.expect(t, "send max:-42 abc", "send max:-42 def", "send max:-43 abc", "send max:-43 def",
			"edit copy.1 uvw", "edit copy.2 xyz", "edit copy.3 uvw", "delete copy.1", "delete copy.2")

		time.Sleep(10 * time.Minute)
		if got := b.history(); got[len(got)-1] != "edit copy.4 xyz" || b.count("delete") != 2 {
			t.Fatalf("the edit is not finished: %q", got)
		}
		b.expectAlerts(t, "приостановлена", "возобновлена")
	})
}

// The first channel is down with half of the album published. An edit goes to
// the second one in the meantime.
func TestEditDoesNotDisturbAHalfPublishedAlbum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		b.limit = 3
		var down atomic.Bool
		down.Store(true)
		b.send = func(channel post.Key, text string) error {
			if channel == first && text != "abc" && down.Load() {
				return post.Unsent(errDown)
			}

			return nil
		}
		b.check = func(_ context.Context, channel post.Channel) error { return b.send(channel.Key, "") }
		b.enqueue(t, "album:a", note{ID: 1, Text: "abcdef"})
		b.start(t)
		time.Sleep(time.Minute)
		b.changeIn(t, "album:a", edited, note{ID: 1, Text: "abcxyz"}, 1)
		time.Sleep(time.Minute)
		b.expect(t, "send max:-42 abc", "send max:-43 abc", "send max:-43 def", "edit copy.2 abc", "edit copy.3 xyz")

		down.Store(false)
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-42 abc", "send max:-43 abc", "send max:-43 def", "edit copy.2 abc", "edit copy.3 xyz",
			"send max:-42 def", "edit copy.1 abc", "edit copy.4 xyz")
		b.expectAlerts(t, "приостановлена", "возобновлена")
	})
}

// The author has replaced the text with a picture. perepost cannot add one to
// a published copy, but removing the copy would be worse than an old text.
func TestEditThatLeavesNoTextKeepsTheCopy(t *testing.T) {
	b := newBench(t)
	b.post(t, note{ID: 1, Text: "text"})
	b.post(t, note{ID: 2, Text: "caption", Media: []string{"a"}})
	b.change(t, edited, note{ID: 1, Media: []string{"poster"}}, 1)
	b.change(t, edited, note{ID: 2, Media: []string{"a"}}, 1)
	b.mustDrain(t)
	b.expect(t, "send max:-42 text", "send max:-42 caption+a", "edit copy.2 ")
	b.expectAlerts(t, "в копии только текст")
}

// An older edit brings the latest text too, so it fails exactly like the newer one.
func TestEditsThatFailAlikeAreToldAboutOnce(t *testing.T) {
	b := newBench(t)
	b.send = func(post.Key, string) error { return &post.Rejection{Message: "400"} }
	b.post(t, note{ID: 1, Text: "post"})
	for _, at := range []int64{3, 2, 1} {
		b.change(t, edited, note{ID: 1, Text: fmt.Sprint("edit ", at)}, at)
	}
	b.mustDrain(t)
	b.expectAlerts(t, "ошибки при переносе", "правка поста")

	for _, at := range []int64{4, 5} { // each of these is news
		b.change(t, edited, note{ID: 1, Text: fmt.Sprint("edit ", at)}, at)
	}
	b.mustDrain(t)
	b.expectAlerts(t, "ошибки при переносе", "правка поста", "правка поста", "правка поста")
}

func TestAlertAboutAChangeNamesThePostAndTheDelivery(t *testing.T) {
	b := newBench(t)
	b.post(t, note{ID: 1, Text: "text"})
	b.change(t, edited, note{ID: 1}, 1)
	b.mustDrain(t)
	b.expectAlerts(t, "правка поста original не перенесена:\n— «max:-42» (source=telegram:-100 post=change:1:")
	if alert := b.alerted()[0]; strings.Count(alert, "source=") != 1 {
		t.Fatalf("the delivery is named twice: %q", alert)
	}
}
