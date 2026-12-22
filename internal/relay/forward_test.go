package relay

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

var errTooBig = post.Final(errors.New("file is too big"))

func TestMediaIsDownloadedOnceAndUploadedForEveryDestination(t *testing.T) {
	b := newBench(t, first, second)
	b.post(t, note{ID: 1, Text: "photo", Media: []string{"a"}})
	b.mustDrain(t)
	b.expect(t, "send max:-42 photo+a", "send max:-43 photo+a")
	if fetched, uploaded := b.count("fetch"), b.count("upload"); fetched != 1 || uploaded != 2 {
		t.Fatalf("fetched %d, uploaded %d", fetched, uploaded)
	}
}

func TestLostAttachmentIsReplacedByALinkThatEditsKeep(t *testing.T) {
	b := newBench(t)
	b.fetch = func(name string) error {
		if name == "big" {
			return errTooBig
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "post", Media: []string{"big"}})
	b.post(t, note{ID: 2, Text: "whole", Media: []string{"small"}})
	b.change(t, edited, note{ID: 1, Text: "edited", Media: []string{"big"}}, 1)
	b.change(t, edited, note{ID: 2, Text: "edited", Media: []string{"small"}}, 1)
	b.mustDrain(t)
	b.expect(t, "send max:-42 post link", "send max:-42 whole+small", "edit copy.1 edited link", "edit copy.2 edited")
	b.expectAlerts(t, "big: file is too big")
}

func TestMediaTheTargetWouldRefuseIsNotDownloaded(t *testing.T) {
	b := newBench(t)
	b.accept = func(name string) error {
		if name == "voice" {
			return errTooBig
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "post", Media: []string{"voice", "photo"}})
	b.mustDrain(t)
	b.expect(t, "send max:-42 post link+photo")
	b.expectAlerts(t, "voice: file is too big")
	if fetched := b.count("fetch"); fetched != 1 {
		t.Fatalf("fetched %d files", fetched)
	}
}

func TestPostWaitsForAnAttachmentButNotForever(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after time.Duration // when the download starts to work
		want  string
	}{
		{"recovered", 10 * time.Minute, "send max:-42 post+a"},
		{"broken for good", 100 * time.Hour, "send max:-42 post link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t)
				start := time.Now()
				b.fetch = func(string) error {
					if time.Since(start) < tc.after {
						return errDown
					}

					return nil
				}
				b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
				b.start(t)
				time.Sleep(patience / 10)
				b.expect(t)
				time.Sleep(patience + maxPause)
				b.expect(t, tc.want)
			})
		})
	}
}

// The other attachments are of no use until the first one is there.
func TestWaitingPostDoesNotDownloadTheRest(t *testing.T) {
	b := newBench(t)
	b.fetch = func(string) error { return errDown }
	b.post(t, note{ID: 1, Text: "post", Media: []string{"a", "b"}})
	b.mustDrain(t)
	b.expect(t)
	if fetched := b.count("fetch"); fetched != 1 {
		t.Fatalf("fetched %d files", fetched)
	}
}

func TestFailedUpload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		want    string
		alerts  []string
	}{
		{"for good", errTooBig, "send max:-42 post link", []string{"a → «max:-42»: file is too big"}},
		{"for a while", errDown, "send max:-42 post+a", []string{"приостановлена", "возобновлена"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBench(t)
				start := time.Now()
				b.upload = func(string) error {
					if time.Since(start) < time.Minute {
						return tc.failure
					}

					return nil
				}
				b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
				b.start(t)
				time.Sleep(10 * time.Minute)
				b.expect(t, tc.want)
				b.expectAlerts(t, tc.alerts...)
			})
		})
	}
}

// A target that takes files inside the message needs them until it is sent. The
// others have a copy of their own by then, and the disk is freed at once.
func TestFilesStayAsLongAsTheTargetNeedsThem(t *testing.T) {
	for holds, want := range map[bool]int{true: 2, false: 0} {
		b := newBench(t)
		b.holds, b.dir = holds, t.TempDir()
		expectFiles := func(want int) {
			t.Helper()
			if files, err := os.ReadDir(b.dir); err != nil || len(files) != want {
				t.Errorf("holds=%t: %d files, want %d, %v", holds, len(files), want, err)
			}
		}
		b.send = func(post.Key, string) error {
			expectFiles(want)

			return nil
		}
		b.post(t, note{ID: 1, Media: []string{"a", "b"}})
		b.mustDrain(t)
		b.expect(t, "send max:-42 +a+b")
		expectFiles(0)
	}
}

func TestPostsWithoutMediaDoNotWaitForTheDisk(t *testing.T) {
	b := newBench(t)
	b.holds = true
	b.relay.disk <- struct{}{} // another source keeps its files
	b.post(t, note{ID: 1, Text: "text"})
	b.mustDrain(t)
	b.expect(t, "send max:-42 text")
}

func TestFinishedDestinationDoesNotDownloadMediaAgain(t *testing.T) {
	b := newBench(t)
	key := b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
	d := store.Delivery{Store: b.db, Source: origin, Post: key, Destination: first}
	if err := d.Finish(t.Context(), store.Done); err != nil {
		t.Fatal(err)
	}
	b.mustDrain(t)
	if fetched, sent := b.count("fetch"), b.count("send"); fetched != 0 || sent != 0 {
		t.Fatalf("fetched %d, sent %d", fetched, sent)
	}
	if got := b.queued(t); got != "" {
		t.Fatalf("queued %q", got)
	}
}

func TestInterruptionDoesNotPrepareAFinishedDestinationAgain(t *testing.T) {
	b := newBench(t, first, second)
	b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.send = func(channel post.Key, _ string) error {
		if channel == second && ctx.Err() == nil {
			cancel()

			return post.Unsent(context.Canceled)
		}

		return nil
	}
	if err := b.relay.Run(ctx, b.src, make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	b.expect(t, "send max:-42 post+a")
	b.mustDrain(t)
	b.expect(t, "send max:-42 post+a", "send max:-43 post+a")
	if uploads := b.count("upload"); uploads != 3 {
		t.Fatalf("%d uploads: only the second destination needs the file again", uploads)
	}
}

func TestEmptyPostLeavesTheQueue(t *testing.T) {
	b := newBench(t)
	b.post(t, note{ID: 1})
	b.mustDrain(t)
	b.expect(t)
	b.expectAlerts(t)
	if got := b.queued(t); got != "" {
		t.Fatalf("queued %q", got)
	}
}

// A poll in a private channel, or a photo there that could not be downloaded:
// readers cannot follow a link either.
func TestPostWithNothingToPublishIsNotDelivered(t *testing.T) {
	b := newBench(t)
	b.private = true
	b.fetch = func(string) error { return errTooBig }
	b.post(t, note{ID: 1, Lost: true})
	b.post(t, note{ID: 2, Media: []string{"photo"}})
	b.mustDrain(t)
	b.expect(t)
	b.expectAlerts(t, "переносить нечего", "переносить нечего")

	b.fetch = nil
	b.redeliver(t, b.alerted()[1])
	b.mustDrain(t)
	b.expect(t, "send max:-42 +photo")
}

func TestIncompletelyParsedPosts(t *testing.T) {
	b := newBench(t)
	for i, payload := range []string{`{"text":"keep this","media":"unexpected"}`, `{"text":`} {
		mid := string(rune('1' + i))
		if err := b.db.Enqueue(t.Context(), origin, mid, store.MessageKey(mid), []byte(payload), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	b.mustDrain(t)
	b.expect(t, "send max:-42 keep this")
	b.expectAlerts(t, "переносим доступную часть", "пост пропущен")
}

// The posts were settled while Telegram did not take the alerts about them.
func TestProblemsReachTheAdminLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.fetch = func(string) error { return errDown }
		b.send = func(_ post.Key, text string) error {
			if text == "bad" {
				return &post.Rejection{Message: "text is too long"}
			}

			return nil
		}
		b.setAlertErr(errDown)
		b.post(t, note{ID: 1, Text: "bad"})
		b.post(t, note{ID: 2, Text: "photo", Media: []string{"a"}})
		b.start(t)
		time.Sleep(patience + maxPause)
		b.expect(t, "send max:-42 photo link")
		m := &Monitor{Store: b.db, Alert: b.alert}
		b.report(t, m)
		b.expectAlerts(t)

		b.setAlertErr(nil)
		b.report(t, m)
		b.report(t, m)
		b.expectAlerts(t, "text is too long", "a: connection refused")
	})
}

// The hour of patience is about the attachment: the platform was up all along.
func TestOutageDoesNotUseUpThePatienceForAnAttachment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		var down atomic.Bool
		down.Store(true)
		b.fetch = func(string) error {
			if down.Load() {
				return errDown
			}

			return nil
		}
		b.check = func(context.Context, post.Channel) error { return b.fetch("") }
		b.post(t, note{ID: 1, Text: "post", Media: []string{"a"}})
		b.start(t)
		time.Sleep(2 * patience)
		b.expect(t)
		down.Store(false)
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-42 post+a")
	})
}
