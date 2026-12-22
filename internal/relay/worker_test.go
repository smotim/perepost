package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

var errDown = errors.New("connection refused")

// outage makes the channel unreachable until up is called.
func (b *bench) outage(channel post.Key) (up func()) {
	var restored atomic.Bool
	reach := func(to post.Key) error {
		if to == channel && !restored.Load() {
			return post.Unsent(errDown)
		}

		return nil
	}
	b.send = func(to post.Key, _ string) error { return reach(to) }
	b.check = func(_ context.Context, to post.Channel) error { return reach(to.Key) }

	return func() { restored.Store(true) }
}

func TestOutageKeepsPostsInTheQueueAndDeliversThemInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		up := b.outage(first)
		b.post(t, note{ID: 1, Text: "one"})
		b.post(t, note{ID: 2, Text: "two"})
		b.start(t)
		time.Sleep(2 * patience) // an outage is waited out without a limit
		b.expect(t)
		b.expectAlerts(t, "приостановлена")
		if n := b.count("send"); n != 1 {
			t.Fatalf("a paused destination must be probed, not published to: %d attempts", n)
		}

		up()
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-42 one", "send max:-42 two")
		b.expectAlerts(t, "приостановлена", "возобновлена")
	})
}

func TestLostRightsPauseTheChannelInsteadOfDrainingTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		var revoked atomic.Bool
		revoked.Store(true)
		b.send = func(post.Key, string) error {
			if revoked.Load() {
				return &post.Rejection{Message: "401 Unauthorized"}
			}

			return nil
		}
		b.check = func(context.Context, post.Channel) error {
			if revoked.Load() {
				return errors.New("токен отозван")
			}

			return nil
		}
		b.post(t, note{ID: 1, Text: "one"})
		b.post(t, note{ID: 2, Text: "two"})
		b.start(t)
		time.Sleep(2 * patience)
		b.expect(t)
		b.expectAlerts(t, "токен отозван")

		revoked.Store(false)
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-42 one", "send max:-42 two")
	})
}

func TestRejectedMessageDoesNotHoldBackTheQueue(t *testing.T) {
	b := newBench(t)
	b.send = func(_ post.Key, text string) error {
		if text == "bad" {
			return &post.Rejection{Message: "text is too long"}
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "bad"})
	b.post(t, note{ID: 2, Text: "good"})
	b.mustDrain(t)
	b.expect(t, "send max:-42 good")
	b.expectAlerts(t, "text is too long")

	b.send = nil // the cause is gone: the operator sends the post again
	b.redeliver(t, b.alerted()[0])
	b.mustDrain(t)
	b.expect(t, "send max:-42 good", "send max:-42 bad")
}

// The channel is back, but the post that was waiting for it is refused.
func TestRejectionEndsThePauseToo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		var up atomic.Bool
		b.send = func(post.Key, string) error {
			if up.Load() {
				return &post.Rejection{Message: "text is too long"}
			}

			return post.Unsent(errDown)
		}
		b.post(t, note{ID: 1, Text: "bad"})
		b.start(t)
		time.Sleep(time.Second)
		up.Store(true)
		time.Sleep(maxPause)
		b.expectAlerts(t, "приостановлена", "text is too long", "возобновлена")
	})
}

func TestOneDestinationDownDoesNotHoldBackTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		up := b.outage(first)
		b.post(t, note{ID: 1, Text: "one"})
		b.post(t, note{ID: 2, Text: "two"})
		b.start(t)
		time.Sleep(time.Hour)
		b.expect(t, "send max:-43 one", "send max:-43 two")

		up()
		time.Sleep(maxPause + time.Second)
		b.expect(t, "send max:-43 one", "send max:-43 two", "send max:-42 one", "send max:-42 two")
	})
}

// The platform takes the connection and does not answer.
func TestHungProbeDoesNotHoldBackTheOtherDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		b.outage(first)
		b.check = func(ctx context.Context, _ post.Channel) error {
			<-ctx.Done()

			return ctx.Err()
		}
		b.start(t)
		for i := range 10 {
			b.post(t, note{ID: i, Text: fmt.Sprint(i)})
			time.Sleep(2 * firstPause)
			if got := len(b.history()); got != i+1 {
				t.Fatalf("%d of %d posts are published at the other destination", got, i+1)
			}
		}
	})
}

// A platform that wants a long pause is not waited for in place: the state of
// the delivery would hold back the opposite route as well.
func TestLongRateLimitIsAPauseOfItsDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		start := time.Now()
		b.send = func(channel post.Key, _ string) error {
			if left := 10*time.Minute - time.Since(start); channel == first && left > 0 {
				return &post.Rejection{Message: "Too Many Requests", Delay: left}
			}

			return nil
		}
		b.post(t, note{ID: 1, Text: "one"})
		b.start(t)
		time.Sleep(9 * time.Minute)
		b.expect(t, "send max:-43 one")
		if n := b.count("send"); n != 2 {
			t.Fatalf("%d attempts: the platform has told when to come back", n)
		}
		time.Sleep(2 * time.Minute)
		b.expect(t, "send max:-43 one", "send max:-42 one")
	})
}

// A post whose parts no longer match the published ones once stopped the whole
// service on every start.
func TestChangedPlanFailsOnlyItsOwnPost(t *testing.T) {
	b := newBench(t)
	key := b.post(t, note{ID: 1, Text: "original"})
	b.post(t, note{ID: 2, Text: "next"})
	d := store.Delivery{Store: b.db, Source: origin, Post: key, Destination: first}
	published := asMessages([]string{"other", "tail"})
	if err := d.Plan(t.Context(), published, false); err != nil {
		t.Fatal(err)
	}
	_ = d.Send(t.Context(), published, func(_ context.Context, m post.Message) ([]string, error) {
		if m.Text == "tail" {
			return nil, post.Unsent(errDown)
		}

		return []string{"mid.other"}, nil
	})
	b.mustDrain(t)
	b.expect(t, "send max:-42 next")
	b.expectAlerts(t, "состав частей поста изменился")
	if key := b.queued(t); key != "" {
		t.Fatalf("still in the queue: %s", key)
	}
}

func TestUnknownOutcomeIsReportedAndNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.send = func(_ post.Key, text string) error {
			if text == "one" {
				return errors.New("response lost")
			}

			return nil
		}
		b.post(t, note{ID: 1, Text: "one"})
		b.post(t, note{ID: 2, Text: "two"})
		b.start(t)
		time.Sleep(firstPause - time.Second)
		b.expect(t)
		time.Sleep(2 * time.Second)
		b.expect(t, "send max:-42 two")
		b.expectAlerts(t, "результат публикации неизвестен")
		b.resume(t) // the next start has nothing to add
		b.expectAlerts(t, "результат публикации неизвестен")
	})
}

// The platform answers 502 to publications while its checks pass.
func TestQueueIsNotDrainedIntoUnknownOutcomes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.send = func(post.Key, string) error { return errors.New("502 Bad Gateway") }
		for i := range 100 {
			b.post(t, note{ID: i, Text: fmt.Sprint(i)})
		}
		b.start(t)
		time.Sleep(time.Hour)
		if n := b.count("send"); n > 17 {
			t.Fatalf("%d posts got an unknown outcome in an hour", n)
		}
	})
}

func TestLatePartOfAnAlbumDoesNotWaitForAnotherDestination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t, first, second)
		up := b.outage(second)
		b.enqueue(t, "album:a", note{ID: 1, Text: "album"})
		b.start(t)
		time.Sleep(time.Minute)
		b.enqueue(t, "album:a", note{ID: 2, Text: "late"})
		b.post(t, note{ID: 3, Text: "next"})
		b.changeIn(t, "album:a", edited, note{ID: 2, Text: "fixed"}, 1)
		time.Sleep(time.Hour)
		published := []string{"send max:-42 album", "send max:-42 late", "send max:-42 next", "edit copy.2 fixed"}
		b.expect(t, published...)

		up()
		time.Sleep(maxPause + time.Second)
		b.expect(t, append(published, "send max:-43 album", "send max:-43 late", "send max:-43 next", "edit copy.5 fixed")...)
	})
}

func TestStopFinishesThePostInHand(t *testing.T) {
	b := newBench(t, first, second)
	b.post(t, note{ID: 1, Text: "one"})
	next := b.post(t, note{ID: 2, Text: "two"})
	b.send = func(channel post.Key, _ string) error {
		if channel == first {
			b.relay.Stop()
		}

		return nil
	}
	if err := b.relay.Run(t.Context(), b.src, make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	b.expect(t, "send max:-42 one", "send max:-43 one")
	if got := b.queued(t); got != next {
		t.Fatalf("queued %q", got)
	}
}

// A post that crashes every time must not restart the service forever.
func TestCrashingPostIsSkipped(t *testing.T) {
	b := newBench(t, first, second)
	crashing := b.post(t, note{ID: 1, Text: "panic"})
	b.post(t, note{ID: 2, Text: "next"})
	for i := 1; i <= maxCrashes; i++ { // each crash stops the service, a restart follows
		err := b.drain(t)
		if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), fmt.Sprintf("%d из %d", i, maxCrashes)) {
			t.Fatalf("crash %d: got %v", i, err)
		}
		if count, err := b.db.Crashes(t.Context(), origin, crashing); err != nil || count != i {
			t.Fatalf("crash %d: recorded %d, %v", i, count, err)
		}
	}
	b.mustDrain(t)
	b.expect(t, "send max:-42 next", "send max:-43 next")
	b.expectAlerts(t, "пост пропущен")
	if count, err := b.db.Crashes(t.Context(), origin, crashing); err != nil || count != 0 {
		t.Errorf("a skipped post must clear its crashes: %d, %v", count, err)
	}
	b.redeliver(t, b.alerted()[0]) // for a version with the bug fixed
}

func TestShutdownWhileSkippingIsHarmless(t *testing.T) {
	b := newBench(t)
	key := b.post(t, note{ID: 1, Text: "panic"})
	for range maxCrashes {
		if _, err := b.db.RecordCrash(t.Context(), origin, key); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.relay.alert = func(ctx context.Context, text string) error {
		cancel()

		return b.alert(ctx, text)
	}
	if err := b.relay.Run(ctx, b.src, make(chan struct{})); err != nil {
		t.Fatalf("shutdown must be clean: %v", err)
	}
	if got := b.queued(t); got != key {
		t.Fatalf("queued %q", got)
	}
	b.mustDrain(t)
	b.report(t, &Monitor{Store: b.db, Alert: b.alert})
	b.expectAlerts(t, "пост пропущен")
	if got := b.queued(t); got != "" {
		t.Fatalf("queued %q", got)
	}
}

func TestStorageFailureStopsTheServiceEvenOnShutdown(t *testing.T) {
	b := newBench(t)
	b.post(t, note{ID: 1, Text: "one"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.send = func(post.Key, string) error {
		b.db.Close()
		cancel()

		return nil
	}
	err := b.relay.Run(ctx, b.src, make(chan struct{}))
	if _, broken := errors.AsType[*store.Failure](err); !broken {
		t.Fatalf("shutdown must not hide a storage failure: %v", err)
	}
}

func TestShutdownDoesNotAlert(t *testing.T) {
	b := newBench(t)
	key := b.post(t, note{ID: 1, Text: "one"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.send = func(post.Key, string) error {
		cancel()

		return post.Unsent(context.Canceled)
	}
	if err := b.relay.Run(ctx, b.src, make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	b.report(t, &Monitor{Store: b.db, Alert: b.alert})
	b.expectAlerts(t)
	if got := b.queued(t); got != key {
		t.Fatalf("queued %q", got)
	}
}

func TestYoungAlbumStaysQueuedOnShutdown(t *testing.T) {
	b := newBench(t)
	b.enqueue(t, "album:a", note{ID: 1, Text: "one"})
	b.mustDrain(t)
	b.expect(t)
	if got := b.queued(t); got != "album:a" {
		t.Fatalf("album lost on shutdown: %q", got)
	}
}

func TestLatePartDoesNotJoinAnInterruptedAlbum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.limit = 3
		b.enqueue(t, "album:a", note{ID: 1, Text: "one"})
		b.enqueue(t, "album:a", note{ID: 2, Text: "2"})
		b.send = func(_ post.Key, text string) error { // "one 2" goes out as "one" and " 2"
			if text != "one" {
				return post.Unsent(errDown)
			}

			return nil
		}
		time.Sleep(store.AlbumWait)
		b.mustDrain(t)
		b.enqueue(t, "album:a", note{ID: 3, Text: "3"})
		time.Sleep(store.AlbumWait)
		b.send = nil
		b.mustDrain(t) // as after a restart: the holds are forgotten
		b.expect(t, "send max:-42 one", "send max:-42  2", "send max:-42 3")
	})
}
