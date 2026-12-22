// Package relay delivers queued posts from an origin platform to a target one.
// It knows neither platform: the adapters in internal/telegram and
// internal/max do the parsing, downloading and publishing.
package relay

import (
	"context"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

// Origin is the platform posts come from.
type Origin interface {
	// Parse reads the saved updates of one post. An error with ok means that
	// only a part of the fields was understood.
	Parse(channel post.Channel, payloads [][]byte) (content post.Content, ok bool, err error)
	// Fetch downloads an attachment of at most limit bytes.
	Fetch(ctx context.Context, m post.Media, limit int64) (post.Attached, error)
	// CheckSource checks that the bot receives the posts of the channel.
	CheckSource(ctx context.Context, channel post.Channel) error
}

// Target is the platform copies are published on. Its errors tell the relay
// what to do: post.Temporary and other repeatable errors wait in the queue, an
// error matching post.ErrRejected is about the message or the channel rights,
// and any other error of Send means the message may have been published.
type Target interface {
	// Check checks that the bot can publish to the channel.
	Check(ctx context.Context, channel post.Channel) error
	// Accept rejects media by what is known before the download.
	Accept(m post.Media) error
	// Limits returns the largest file and the largest total of one post.
	Limits() (file, total int64)
	// HoldsFiles reports that Send needs the files of the whole post.
	HoldsFiles() bool
	Upload(ctx context.Context, f post.Attached) (post.Upload, error)
	// Compose lays a new post out as messages, Revise lays an edited text over
	// an existing copy: its caption and the texts that follow.
	Compose(text post.RichText, uploads []post.Upload, preview bool) []post.Message
	Revise(text post.RichText, captioned, preview bool) (caption post.Message, texts []post.Message)
	Send(ctx context.Context, channel post.Key, m post.Message) ([]string, error)
	Edit(ctx context.Context, channel post.Key, c post.Copy, m post.Message) error
	Delete(ctx context.Context, channel post.Key, c post.Copy) error
}

// Destination is a channel copies go to.
type Destination struct {
	post.Channel
	Sync post.Sync
}

// Source is a channel together with the destinations of its posts. Each source
// has its own queue: order matters within a channel only, and a long video
// upload in one channel must not hold back the others.
type Source struct {
	post.Channel
	Origin Origin
	Target Target
	To     []*Destination
}

// Connect adds a destination. A pair met in several routes is one destination
// with everything the routes ask to synchronize.
func (s *Source) Connect(channel post.Channel, sync post.Sync) {
	for _, dst := range s.To {
		if dst.Key == channel.Key {
			dst.Sync = dst.Sync.Union(sync)

			return
		}
	}
	s.To = append(s.To, &Destination{Channel: channel, Sync: sync})
}

func (s *Source) destinations() []post.Key {
	keys := make([]post.Key, len(s.To))
	for i, dst := range s.To {
		keys[i] = dst.Key
	}

	return keys
}

// Sync is the union of what the destinations need: the changes to receive.
func (s *Source) Sync() post.Sync {
	var sync post.Sync
	for _, dst := range s.To {
		sync = sync.Union(dst.Sync)
	}

	return sync
}

// Alert writes to the admin.
type Alert func(ctx context.Context, text string) error

// Tell writes to the admin what must not get lost: a message that does not get
// through is saved, and the monitor sends it later.
func (send Alert) Tell(ctx context.Context, db *store.Store, text string) error {
	if send(ctx, text) == nil {
		return nil
	}

	return db.SaveAlert(ctx, text)
}

type Relay struct {
	store *store.Store
	alert Alert
	disk  chan struct{} // only one post keeps its files on disk at a time
	stop  chan struct{} // closed by Stop
	tick  time.Duration // how often to look into the queue
}

func New(db *store.Store, alert Alert) *Relay {
	return &Relay{store: db, alert: alert, disk: make(chan struct{}, 1), stop: make(chan struct{}), tick: 250 * time.Millisecond}
}

// Stop makes every Run return after the post in hand. The queue stays.
func (r *Relay) Stop() { close(r.stop) }

func (r *Relay) tell(ctx context.Context, text string) error {
	return r.alert.Tell(ctx, r.store, text)
}
