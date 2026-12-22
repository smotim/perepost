package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/smotim/perepost/internal/config"
	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/relay"
	"github.com/smotim/perepost/internal/store"
)

// platform is what a client has to do to take part in routes in both directions.
type platform interface {
	relay.Origin
	relay.Target
	Resolve(ctx context.Context, ref string) (post.Channel, error)
}

type platforms map[post.Platform]platform

// reference is a channel the way the routes name it.
type reference struct {
	platform post.Platform
	name     string
}

func (r reference) String() string { return string(r.platform) + " " + r.name }

// connector finds the channels of the routes, each of them once.
type connector struct {
	platforms platforms
	db        *store.Store
	channels  map[reference]*post.Channel // nil: absent
	absent    []reference
	problem   error // why the first of the channels was not found
}

// connect turns routes into sources with their destinations. A channel the bot
// cannot reach does not stop the others. If its id is known, the posts wait in
// the queue and the health check reports it; otherwise the routes go on without
// it until it is found. connect fails when a platform does not answer or when
// there is nothing left to relay.
func connect(ctx context.Context, p platforms, db *store.Store, routes []config.Route) ([]*relay.Source, []reference, error) {
	c := &connector{platforms: p, db: db, channels: map[reference]*post.Channel{}}
	var sources []*relay.Source
	for _, route := range routes {
		target := route.Origin.Opposite()
		from, err := c.resolve(ctx, route.Origin, route.From)
		if err != nil {
			return nil, nil, err
		}
		to, err := c.resolve(ctx, target, route.To)
		if err != nil {
			return nil, nil, err
		}
		if len(to) == 0 {
			continue
		}
		for _, channel := range from {
			at := slices.IndexFunc(sources, func(s *relay.Source) bool { return s.Key == channel.Key })
			if at < 0 {
				at = len(sources)
				sources = append(sources, &relay.Source{Channel: channel, Origin: p[route.Origin], Target: p[target]})
			}
			for _, dst := range to {
				sources[at].Connect(dst, route.Sync)
			}
		}
	}
	if len(sources) == 0 {
		return nil, nil, c.problem
	}

	return sources, c.absent, nil
}

func (c *connector) resolve(ctx context.Context, on post.Platform, names []string) ([]post.Channel, error) {
	var found []post.Channel
	for _, name := range names {
		ref := reference{on, name}
		channel, seen := c.channels[ref]
		if !seen {
			var err error
			if channel, err = c.find(ctx, ref); err != nil {
				return nil, err
			}
			c.channels[ref] = channel
		}
		if channel != nil {
			found = append(found, *channel)
		}
	}

	return found, nil
}

// find asks the platform for the channel and remembers its id. A channel that
// was renamed, made private or lost the bot is not found by name any more, but
// its posts must not be lost.
func (c *connector) find(ctx context.Context, ref reference) (*post.Channel, error) {
	note := "channel " + ref.String()
	channel, err := c.platforms[ref.platform].Resolve(ctx, ref.name)
	if err == nil {
		_, err = c.db.SetNote(ctx, note, strconv.FormatInt(channel.ID, 10))

		return &channel, err
	}
	if !post.IsFinal(err) {
		return nil, err // the platform is down, or the settings are wrong
	}
	if c.problem == nil {
		c.problem = err
	}
	saved, noteErr := c.db.Note(ctx, note)
	if noteErr != nil {
		return nil, noteErr
	}
	id, notID := strconv.ParseInt(cmp.Or(saved, ref.name), 10, 64)
	if notID != nil || id >= 0 { // channel ids are negative on both platforms
		slog.Error("канал не найден, маршруты работают без него", "channel", ref, "err", err)
		c.absent = append(c.absent, ref)

		return nil, nil
	}
	slog.Error("канал не найден, использую известный id", "channel", ref, "id", id, "err", err)

	return &post.Channel{Key: post.Key{Platform: ref.platform, ID: id}, Title: ref.name}, nil
}

// errReload asks to start again with fresh routes.
var errReload = errors.New("маршруты изменились")

// absentChecks look for the channels that were not found and reload the routes
// when one of them appears.
func absentChecks(p platforms, absent []reference, reload func()) []relay.Check {
	checks := make([]relay.Check, len(absent))
	for i, ref := range absent {
		checks[i] = relay.Check{Name: "absent " + ref.String(), Run: func(ctx context.Context) error {
			_, err := p[ref.platform].Resolve(ctx, ref.name)
			if err == nil {
				reload()
			}

			return err
		}}
	}

	return checks
}

// syncOf returns what to receive from every source of the platform.
func syncOf(sources []*relay.Source, on post.Platform) map[int64]post.Sync {
	needs := map[int64]post.Sync{}
	for _, src := range sources {
		if src.Platform == on {
			needs[src.ID] = src.Sync()
		}
	}

	return needs
}

func union(needs map[int64]post.Sync) post.Sync {
	var sync post.Sync
	for _, s := range needs {
		sync = sync.Union(s)
	}

	return sync
}

// describe renders the routes for the log and the startup message.
func describe(sources []*relay.Source) string {
	names := map[post.Platform]string{post.Telegram: "Telegram", post.MAX: "MAX"}
	lines := make([]string, 0, len(sources))
	for _, src := range sources {
		titles := make([]string, len(src.To))
		for i, dst := range src.To {
			titles[i] = "«" + dst.Title + "»"
		}
		lines = append(lines, fmt.Sprintf("%s «%s» → %s %s", names[src.Platform], src.Title, names[src.Platform.Opposite()], strings.Join(titles, ", ")))
	}

	return strings.Join(lines, "\n")
}
