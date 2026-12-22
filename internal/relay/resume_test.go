package relay

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

// lose leaves a publication with an unknown outcome nobody has told about.
func (b *bench) lose(t *testing.T, key string) {
	t.Helper()
	d := store.Delivery{Store: b.db, Source: origin, Post: key, Destination: first}
	err := d.Send(t.Context(), asMessages([]string{"text"}), func(context.Context, post.Message) ([]string, error) {
		return nil, errors.New("response lost")
	})
	if !errors.Is(err, store.ErrUnknownOutcome) {
		t.Fatal(err)
	}
}

func TestResumeTellsAboutInterruptedPublications(t *testing.T) {
	b := newBench(t)
	b.lose(t, "message:1")
	b.lose(t, "message:2")
	b.resume(t)
	b.resume(t)
	b.expectAlerts(t, "результат публикации неизвестен (см. README), проверьте эти посты в канале назначения:"+
		"\n— source=telegram:-100 post=message:1 destination=max:-42\n— source=telegram:-100 post=message:2 destination=max:-42")
}

// Two posts wait for the second channel when it leaves the routes. Neither of
// them has been tried there more than once.
func TestResumeTellsAboutPostsOfAChannelThatHasLeft(t *testing.T) {
	b := newBench(t, first, second)
	up := b.outage(second)
	b.post(t, note{ID: 1, Text: "one"})
	b.post(t, note{ID: 2, Text: "two"})
	b.mustDrain(t)
	all := b.src.To
	b.src.To = all[:1]
	b.resume(t)
	b.mustDrain(t)
	b.expect(t, "send max:-42 one", "send max:-42 two")
	b.expectAlerts(t, "приостановлена", "посты не отправлены в каналы, которых больше нет в маршрутах:"+
		"\n— source=telegram:-100 post=message:1 destination=max:-43\n— source=telegram:-100 post=message:2 destination=max:-43")

	up()
	b.src.To = all
	b.redeliver(t, b.alerted()[1])
	b.resume(t)
	b.mustDrain(t)
	b.expect(t, "send max:-42 one", "send max:-42 two", "send max:-43 one")
}

// The second channel appears while a post waits for the first one, and an
// older post is sent again.
func TestResumeKeepsOldPostsFromANewChannel(t *testing.T) {
	b := newBench(t)
	b.send = func(post.Key, string) error { return &post.Rejection{Message: "400"} }
	b.post(t, note{ID: 1, Text: "refused"})
	b.mustDrain(t)
	up := b.outage(first)
	b.post(t, note{ID: 2, Text: "waiting"})
	b.mustDrain(t)
	b.redeliver(t, b.alerted()[0])
	b.src.Connect(post.Channel{Key: second}, both)
	b.resume(t)
	b.post(t, note{ID: 3, Text: "new"})
	up()
	b.mustDrain(t)
	b.expect(t, "send max:-42 refused", "send max:-42 waiting", "send max:-42 new", "send max:-43 new")
}

// The album has never been tried, so its parts are not frozen when its edit
// comes. The admin must know that the edit waits for the album.
func TestEditOfAnAlbumThatHasNotGoneOutFollowsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.enqueue(t, "album:a", note{ID: 1, Text: "original"})
		time.Sleep(store.AlbumWait)
		all := b.src.To
		b.src.To = nil
		b.resume(t)
		b.src.To = all
		b.resume(t)
		b.changeIn(t, "album:a", edited, note{ID: 1, Text: "edited"}, 1)
		b.mustDrain(t)
		b.expectAlerts(t, "больше нет в маршрутах", "(source=telegram:-100 post=album:a destination=max:-42): копия вышла не целиком")

		b.redeliver(t, b.alerted()[1])
		b.resume(t)
		b.mustDrain(t)
		b.expect(t, "send max:-42 original", "edit copy.1 edited")
	})
}

// The second channel has missed both the post and its last edit. The edit that
// waits for the post there is older than the text of the other copy.
func TestEditThatHasWaitedBringsTheLatestText(t *testing.T) {
	b := newBench(t, first, second)
	b.send = func(channel post.Key, _ string) error {
		if channel == second {
			return &post.Rejection{Message: "400"}
		}

		return nil
	}
	b.post(t, note{ID: 1, Text: "original"})
	b.change(t, edited, note{ID: 1, Text: "edited"}, 1)
	b.mustDrain(t)
	all := b.src.To
	b.src.To = all[:1]
	b.resume(t)
	b.change(t, edited, note{ID: 1, Text: "edited again"}, 2)
	b.mustDrain(t)

	b.send = nil
	b.src.To = all
	b.redeliver(t, b.alerted()[0])
	b.resume(t)
	b.mustDrain(t)
	b.expect(t, "send max:-42 original", "edit copy.1 edited", "edit copy.1 edited again", "send max:-43 original", "edit copy.2 edited again")
}

// What the admin has not been told must survive anything: Telegram may be
// down, and the process may be killed at any moment.
func TestResumeDoesNotLoseItsAlerts(t *testing.T) {
	b := newBench(t, first, second)
	b.outage(second)
	b.post(t, note{ID: 1, Text: "post"})
	b.mustDrain(t)
	b.lose(t, "message:2")
	b.src.To = b.src.To[:1]
	for range 2 { // killed while telling about the first problem, then again
		func() {
			defer func() { _ = recover() }()
			_ = Resume(t.Context(), b.db, func(context.Context, string) error { panic("killed") }, []*Source{b.src})
		}()
	}
	b.setAlertErr(errDown)
	b.resume(t)
	b.setAlertErr(nil)
	b.resume(t) // the monitor has the rest to tell
	b.report(t, &Monitor{Store: b.db, Alert: b.alert})
	b.expectAlerts(t, "приостановлена", "больше нет в маршрутах:\n— source=telegram:-100 post=message:1", "результат публикации неизвестен")
}
