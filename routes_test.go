package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/smotim/perepost/internal/config"
	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/relay"
	"github.com/smotim/perepost/internal/store"
)

// directory is a platform that only finds channels.
type directory struct {
	platform
	name  post.Platform
	ids   map[string]int64
	fails map[string]error
	asked []string
}

func (d *directory) Resolve(_ context.Context, ref string) (post.Channel, error) {
	d.asked = append(d.asked, ref)
	if err := d.fails[ref]; err != nil {
		return post.Channel{}, err
	}
	id, ok := d.ids[ref]
	if !ok {
		return post.Channel{}, post.Final(fmt.Errorf("%s: chat not found", ref))
	}

	return post.Channel{Key: post.Key{Platform: d.name, ID: id}, Title: "Title " + ref}, nil
}

func directories() (platforms, *directory, *directory) {
	tg := &directory{name: post.Telegram, ids: map[string]int64{"@news": -100, "-100": -100, "@digest": -101}, fails: map[string]error{}}
	mx := &directory{name: post.MAX, ids: map[string]int64{"-1": -1, "-2": -2, "name": -3}, fails: map[string]error{}}

	return platforms{post.Telegram: tg, post.MAX: mx}, tg, mx
}

func testStore(t *testing.T) *store.Store {
	t.Helper()

	return openStore(t, filepath.Join(t.TempDir(), "queue.sqlite"))
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	return db
}

// outline renders sources with what each destination synchronizes.
func outline(sources []*relay.Source) string {
	var out []string
	for _, src := range sources {
		line := src.String() + " →"
		for _, dst := range src.To {
			line += " " + dst.String()
			if dst.Sync.Edits {
				line += "+edits"
			}
			if dst.Sync.Deletes {
				line += "+deletes"
			}
		}
		out = append(out, line)
	}

	return strings.Join(out, "\n")
}

func TestConnectMergesRoutes(t *testing.T) {
	p, tg, mx := directories()
	sources, absent, err := connect(t.Context(), p, testStore(t), []config.Route{
		{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{"-1"}},
		{Origin: post.Telegram, From: config.Refs{"@digest", "-100"}, To: config.Refs{"-1", "-2"}, Sync: post.Sync{Edits: true}},
		{Origin: post.MAX, From: config.Refs{"-1"}, To: config.Refs{"@news"}, Sync: post.Sync{Deletes: true}},
		{Origin: post.MAX, From: config.Refs{"-1"}, To: config.Refs{"@news"}, Sync: post.Sync{Edits: true}},
	})
	if err != nil || len(absent) != 0 {
		t.Fatalf("absent %v, %v", absent, err)
	}
	// @news and -100 are the same channel.
	const want = "telegram:-100 → max:-1+edits max:-2+edits\ntelegram:-101 → max:-1+edits max:-2+edits\nmax:-1 → telegram:-100+edits+deletes"
	if got := outline(sources); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if !slices.Equal(tg.asked, []string{"@news", "@digest", "-100"}) || !slices.Equal(mx.asked, []string{"-1", "-2"}) {
		t.Errorf("each name is looked up once: %q, %q", tg.asked, mx.asked)
	}
	if sources[0].Origin != relay.Origin(tg) || sources[0].Target != relay.Target(mx) || sources[2].Origin != relay.Origin(mx) || sources[2].Target != relay.Target(tg) {
		t.Error("platforms are mixed up")
	}
	if got := syncOf(sources, post.MAX); len(got) != 1 || got[-1] != (post.Sync{Edits: true, Deletes: true}) {
		t.Errorf("MAX intake %v", got)
	}
	if got := union(syncOf(sources, post.Telegram)); got != (post.Sync{Edits: true}) {
		t.Errorf("Telegram events %v", got)
	}
}

func TestConnectGoesOnWithoutAMissingChannel(t *testing.T) {
	p, _, _ := directories()
	sources, absent, err := connect(t.Context(), p, testStore(t), []config.Route{
		{Origin: post.Telegram, From: config.Refs{"@news", "@gone"}, To: config.Refs{"-1", "renamed"}},
		{Origin: post.Telegram, From: config.Refs{"@digest"}, To: config.Refs{"renamed", "42"}}, // nowhere to relay
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := outline(sources); got != "telegram:-100 → max:-1" {
		t.Errorf("sources\n%s", got)
	}
	// A positive number is not a channel id: the minus is missing.
	if want := []reference{{post.Telegram, "@gone"}, {post.MAX, "renamed"}, {post.MAX, "42"}}; !slices.Equal(absent, want) {
		t.Errorf("absent %v, want %v", absent, want)
	}
}

// Posts of a channel with a known id wait in the queue until the bot is back.
func TestConnectKeepsChannelsItKnowsTheIDOf(t *testing.T) {
	p, tg, mx := directories()
	db := testStore(t)
	routes := []config.Route{{Origin: post.Telegram, From: config.Refs{"@news", "-555"}, To: config.Refs{"name"}}}
	const want = "telegram:-100 → max:-3\ntelegram:-555 → max:-3"
	for range 2 {
		sources, absent, err := connect(t.Context(), p, db, routes)
		if err != nil || len(absent) != 0 || outline(sources) != want {
			t.Fatalf("absent %v, %v, sources\n%s", absent, err, outline(sources))
		}
		// Before the next start both channels lose their names.
		delete(tg.ids, "@news")
		delete(mx.ids, "name")
	}

	// The name now belongs to another channel.
	tg.ids["@news"], mx.ids["name"] = -777, -3
	if sources, _, err := connect(t.Context(), p, db, routes); err != nil || outline(sources) != "telegram:-777 → max:-3\ntelegram:-555 → max:-3" {
		t.Fatalf("%v, sources\n%s", err, outline(sources))
	}
}

func TestConnectFails(t *testing.T) {
	down, mistake := errors.New("connection refused"), fmt.Errorf("group: %w", post.ErrNotChannel)
	for _, tc := range []struct {
		name string
		to   string
		err  error
		want string
	}{
		{"nothing to relay", "missing", nil, "missing: chat not found"},
		{"platform is down", "-1", down, "connection refused"},
		{"not a channel", "-1", mistake, "это не канал"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, mx := directories()
			mx.fails[tc.to] = tc.err
			_, _, err := connect(t.Context(), p, testStore(t), []config.Route{
				{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{tc.to}},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAbsentChannelReloadsTheRoutesWhenItAppears(t *testing.T) {
	p, _, mx := directories()
	reloads := 0
	checks := absentChecks(p, []reference{{post.MAX, "renamed"}, {post.Telegram, "@gone"}}, func() { reloads++ })
	if len(checks) != 2 || checks[0].Name == checks[1].Name {
		t.Fatalf("checks %v", checks)
	}
	if err := checks[0].Run(t.Context()); err == nil || reloads != 0 {
		t.Fatalf("still absent: %v, %d reloads", err, reloads)
	}
	mx.ids["renamed"] = -9
	if err := checks[0].Run(t.Context()); err != nil || reloads != 1 {
		t.Fatalf("appeared: %v, %d reloads", err, reloads)
	}
}

func TestDescribe(t *testing.T) {
	p, _, _ := directories()
	sources, _, err := connect(t.Context(), p, testStore(t), []config.Route{
		{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{"-1", "-2"}},
		{Origin: post.MAX, From: config.Refs{"name"}, To: config.Refs{"@digest"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = "Telegram «Title @news» → MAX «Title -1», «Title -2»\nMAX «Title name» → Telegram «Title @digest»"
	if got := describe(sources); got != want {
		t.Errorf("got\n%s", got)
	}
}
