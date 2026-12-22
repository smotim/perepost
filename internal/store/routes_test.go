package store

import (
	"slices"
	"testing"

	"github.com/smotim/perepost/internal/post"
)

// reroute is a start with these destinations of the Telegram channel, or
// without the channel when there are none.
func reroute(t *testing.T, db *Store, destinations ...post.Key) {
	t.Helper()
	routes := map[post.Key][]post.Key{maxChannel: {tgChannel}}
	if len(destinations) > 0 {
		routes[tgChannel] = destinations
	}
	if err := db.Reroute(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
}

func redeliver(t *testing.T, d Delivery) {
	t.Helper()
	if err := d.Store.Redeliver(t.Context(), d.Source.String(), d.Post, d.Destination.String()); err != nil {
		t.Fatal(err)
	}
}

// expectWaiting checks which channels the post still has to reach.
func expectWaiting(t *testing.T, db *Store, key string, want ...post.Key) {
	t.Helper()
	left, err := db.Unfinished(t.Context(), tgChannel, key, []post.Key{maxChannel, maxSecond})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(left, want) {
		t.Fatalf("%s goes to %v, want %v", key, left, want)
	}
}

func TestNewDestinationGetsOnlyNewPosts(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel)
	enqueue(t, db, tgChannel, "8", "message:8", "old")
	reroute(t, db, maxChannel, maxSecond)
	enqueue(t, db, tgChannel, "9", "message:9", "new")
	reroute(t, db, maxChannel, maxSecond)
	expectWaiting(t, db, "message:8", maxChannel)
	expectWaiting(t, db, "message:9", maxChannel, maxSecond)
	expectUnreported(t, db, Failed)
}

// Correcting a wrong channel in the settings must not lose the posts.
func TestReplacedDestinationGetsTheQueue(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel)
	enqueue(t, db, tgChannel, "7", "message:7", "delivered")
	finish(t, Delivery{Store: db, Source: tgChannel, Post: "message:7", Destination: maxChannel}, Done)
	complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel))
	enqueue(t, db, tgChannel, "8", "message:8", "post")
	// Perepost's own message has the same number in another channel.
	own := Delivery{Store: db, Source: maxChannel, Post: "message:m", Destination: tgSecond}
	if err := own.set(t.Context(), Done, []string{"8"}, nil); err != nil {
		t.Fatal(err)
	}
	reroute(t, db, maxSecond)
	expectWaiting(t, db, "message:8", maxSecond)
	first := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	expectUnreported(t, db, Failed, first)

	reroute(t, db, maxChannel) // the correction was wrong too
	second := first
	second.Destination = maxSecond
	expectUnreported(t, db, Failed, first, second)
}

// A database of an older version does not know where its posts were going, only
// what it has started.
func TestFirstRerouteAfterAnUpgrade(t *testing.T) {
	db := testStore(t)
	for _, mid := range []string{"7", "8"} {
		enqueue(t, db, tgChannel, mid, MessageKey(mid), "post")
	}
	started := Delivery{Store: db, Source: tgChannel, Post: "message:7", Destination: maxSecond}
	if err := started.set(t.Context(), partial, []string{"copy"}, nil); err != nil {
		t.Fatal(err)
	}
	reroute(t, db, maxChannel)
	expectWaiting(t, db, "message:7", maxChannel)
	expectWaiting(t, db, "message:8", maxChannel, maxSecond)
	expectUnreported(t, db, Failed, started)
}

// Nobody knows where these posts were going either. With nothing to report they
// must not disappear: they wait for their source to come back.
func TestFirstRerouteKeepsThePostsOfOtherSources(t *testing.T) {
	db := testStore(t)
	enqueue(t, db, tgChannel, "8", "message:8", "post")
	for _, neighbour := range []Delivery{
		{Store: db, Source: tgChannel, Post: "message:7", Destination: maxChannel},
		{Store: db, Source: tgSecond, Post: "message:8", Destination: maxChannel},
	} {
		finish(t, neighbour, Done)
	}
	reroute(t, db)
	expectUnreported(t, db, Failed)
	reroute(t, db, maxChannel)
	if p := next(t, db, tgChannel, maxChannel); p.Key != "message:8" || len(p.Payloads) != 1 {
		t.Fatalf("got %+v", p)
	}
}

func TestPostsOfARemovedDestinationAreReportedAndCanReturn(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel, maxSecond)
	for _, mid := range []string{"7", "8", "9"} {
		enqueue(t, db, tgChannel, mid, MessageKey(mid), "contents")
	}
	to := func(key string, dst post.Key) Delivery {
		return Delivery{Store: db, Source: tgChannel, Post: key, Destination: dst}
	}
	finish(t, to("message:7", maxSecond), Done)
	half := to("message:9", maxSecond)
	if err := half.set(t.Context(), partial, []string{"copy"}, nil); err != nil {
		t.Fatal(err)
	}
	// An edit of a post, an echo and an edit of perepost's own message.
	own := Delivery{Store: db, Source: maxChannel, Post: "message:m", Destination: tgChannel}
	if err := own.set(t.Context(), Done, []string{"10"}, nil); err != nil {
		t.Fatal(err)
	}
	enqueue(t, db, tgChannel, "10", "message:10", "echo")
	for _, mid := range []string{"8", "10"} {
		if err := db.EnqueueChange(t.Context(), tgChannel, Change{Mid: mid, Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	edit := to(scan[string](t, db, `SELECT post FROM inbox WHERE post GLOB 'change:8:*'`), maxSecond)

	reroute(t, db, maxChannel)
	expectWaiting(t, db, "message:7", maxChannel)
	expectWaiting(t, db, "message:8", maxChannel)
	expectUnreported(t, db, Failed, half, to("message:8", maxSecond), edit)
	if err := db.Reported(t.Context(), half, to("message:8", maxSecond), edit); err != nil {
		t.Fatal(err)
	}
	expectUnreported(t, db, Failed)
	for range 6 {
		p := next(t, db, tgChannel, maxChannel)
		finish(t, to(p.Key, maxChannel), Done)
		complete(t, db, tgChannel, p)
	}
	if p := next(t, db, tgChannel, maxChannel); p.Found() {
		t.Fatalf("the queue has more: %+v", p)
	}

	// Returned too early, while the channel is still out of the routes.
	redeliver(t, to("message:8", maxSecond))
	reroute(t, db, maxChannel)
	expectUnreported(t, db, Failed, to("message:8", maxSecond), edit)

	redeliver(t, to("message:8", maxSecond))
	reroute(t, db, maxChannel, maxSecond)
	expectUnreported(t, db, Failed)
	for _, key := range []string{"message:8", edit.Post} {
		p := next(t, db, tgChannel, maxChannel, maxSecond)
		if p.Key != key || len(p.Payloads) != 1 || (p.Root == "message:8") != p.IsChange() {
			t.Fatalf("got %+v, want %s", p, key)
		}
		expectWaiting(t, db, key, maxSecond)
		finish(t, to(key, maxSecond), Done)
		complete(t, db, tgChannel, p)
	}
}

// Nobody reads the queue of a source without routes.
func TestPostsOfARemovedSourceLeaveTheQueue(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel)
	enqueue(t, db, tgChannel, "7", "message:7", "failed long ago")
	finish(t, Delivery{Store: db, Source: tgChannel, Post: "message:7", Destination: maxChannel}, Failed)
	complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel))
	enqueue(t, db, tgChannel, "8", "message:8", "post")
	reroute(t, db)
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	expectUnreported(t, db, Failed, d)
	if p := next(t, db, tgChannel, maxChannel); p.Found() {
		t.Fatalf("the post still waits: %+v", p)
	}
	redeliver(t, d)
	reroute(t, db, maxChannel)
	if p := next(t, db, tgChannel, maxChannel); len(p.Payloads) != 1 || string(p.Payloads[0]) != "post" {
		t.Fatalf("contents not restored: %+v", p)
	}
}

// An old post returned by the operator is not for a channel that joined the
// routes after it, whether the channel stays or leaves again.
func TestReturnedPostIsForTheChannelsOfItsTime(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel)
	enqueue(t, db, tgChannel, "8", "message:8", "old")
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	finish(t, d, Failed)
	complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel))
	reroute(t, db, maxChannel, maxSecond)
	redeliver(t, d)
	reroute(t, db, maxChannel)
	expectUnreported(t, db, Failed)
	reroute(t, db, maxChannel, maxSecond)
	expectWaiting(t, db, "message:8", maxChannel)
}

// The rest of an album can come after a restart with other routes.
func TestRerouteDoesNotCutAnAlbum(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel, maxSecond)
	enqueue(t, db, tgChannel, "1", "album:a", `{"message_id":1}`)
	reroute(t, db, maxChannel)
	enqueue(t, db, tgChannel, "2", "album:a", `{"message_id":2}`)
	if p := next(t, db, tgChannel, maxChannel); p.Key != "album:a" || len(p.Payloads) != 2 {
		t.Fatalf("got %+v", p)
	}
}

// A late part comes right before the restart. Its album has been tried already
// and is out, or could not be sent and waits.
func TestLatePartIsReportedOnItsOwn(t *testing.T) {
	for name, out := range map[string]bool{"the album is out": true, "the album waits": false} {
		t.Run(name, func(t *testing.T) {
			db := testStore(t)
			reroute(t, db, maxChannel, maxSecond)
			album := `{"message_id":1}`
			enqueue(t, db, tgChannel, "1", "album:a", album)
			freeze(t, db, tgChannel, "album:a", album)
			waiting := []string{"album:a", "album:a#2"}
			if out {
				waiting = waiting[1:]
				for _, dst := range []post.Key{maxChannel, maxSecond} {
					finish(t, Delivery{Store: db, Source: tgChannel, Post: "album:a", Destination: dst}, Done)
				}
				complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel, maxSecond))
			}
			enqueue(t, db, tgChannel, "2", "album:a", `{"message_id":2}`)
			reroute(t, db, maxChannel)
			lost := make([]Delivery, len(waiting))
			for i, key := range waiting {
				lost[i] = Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxSecond}
			}
			expectUnreported(t, db, Failed, lost...)
			expectWaiting(t, db, waiting[0], maxChannel)
		})
	}
}

// An album can leave the queue without an attempt. What comes of it later is a
// post of its own: it is for the channels of its time, and the album returns
// exactly as it was.
func TestRestOfAnAlbumThatHasLeftTheQueue(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, Delivery){
		"its source was out of the routes": func(t *testing.T, album Delivery) {
			reroute(t, album.Store)
		},
		"it was for nobody": func(t *testing.T, album Delivery) {
			finish(t, album, Failed)
			complete(t, album.Store, tgChannel, next(t, album.Store, tgChannel, maxChannel))
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := testStore(t)
			album := Delivery{Store: db, Source: tgChannel, Post: "album:a", Destination: maxChannel}
			reroute(t, db, maxChannel)
			enqueue(t, db, tgChannel, "1", "album:a", `{"message_id":1}`)
			leave(t, album)
			if err := db.Reported(t.Context(), album); err != nil {
				t.Fatal(err)
			}
			reroute(t, db, maxChannel, maxSecond)
			enqueue(t, db, tgChannel, "2", "album:a", `{"message_id":2}`)
			reroute(t, db, maxChannel)
			rest := Delivery{Store: db, Source: tgChannel, Post: "album:a#2", Destination: maxSecond}
			expectUnreported(t, db, Failed, rest)

			redeliver(t, album)
			reroute(t, db, maxChannel, maxSecond)
			for _, key := range []string{album.Post, rest.Post} {
				p := next(t, db, tgChannel, maxChannel, maxSecond)
				if p.Key != key || len(p.Payloads) != 1 {
					t.Fatalf("got %+v, want %s", p, key)
				}
				expectWaiting(t, db, key, maxChannel)
				finish(t, Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxChannel}, Done)
				complete(t, db, tgChannel, p)
			}
		})
	}
}

// The operator has named only the first message of an album published by
// perepost, so the second is taken for a post of the author.
func TestOwnPartIsNotSavedWithTheAlbum(t *testing.T) {
	db := testStore(t)
	// The other channel numbers its messages alike.
	if err := db.exec(t.Context(), `INSERT INTO published(channel, mid) VALUES (?, '1'), (?, '2')`, tgChannel.String(), tgSecond.String()); err != nil {
		t.Fatal(err)
	}
	for _, mid := range []string{"1", "2"} {
		enqueue(t, db, tgChannel, mid, "album:a", `{"message_id":`+mid+`}`)
	}
	finish(t, Delivery{Store: db, Source: tgChannel, Post: "album:a", Destination: maxChannel}, Failed)
	complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel))
	if parts := scan[string](t, db, `SELECT group_concat(mid) FROM album_parts`); parts != "2" {
		t.Fatalf("saved parts: %s", parts)
	}
}

// Whatever is in the queue, the bot has to start.
func TestRerouteTakesAnUnreadableChange(t *testing.T) {
	db := testStore(t)
	reroute(t, db, maxChannel, maxSecond)
	enqueue(t, db, tgChannel, "change:x", "change:x", "not json")
	reroute(t, db, maxChannel)
	expectUnreported(t, db, Failed, Delivery{Store: db, Source: tgChannel, Post: "change:x", Destination: maxSecond})
}
