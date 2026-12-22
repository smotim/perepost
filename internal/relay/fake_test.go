package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

// note is a post of the fake origin: a queue payload in JSON.
type note struct {
	ID    int      `json:"message_id"`
	Text  string   `json:"text"`
	Media []string `json:"media,omitempty"`
	Lost  bool     `json:"lost,omitempty"`
}

func (n note) json() []byte {
	data, _ := json.Marshal(n)

	return data
}

// platform is a fake of both sides. A message is published under its text,
// which holds "+name" for every attachment.
type platform struct {
	mu    sync.Mutex
	log   []string // "send max:-42 text", "edit id text", "delete id"
	ids   int
	calls map[string]int

	// Hooks replace the successful answers.
	send    func(channel post.Key, text string) error
	edit    func(id string) error
	remove  func(id string) error
	check   func(ctx context.Context, channel post.Channel) error
	accept  func(name string) error
	fetch   func(name string) error
	upload  func(name string) error
	holds   bool
	private bool   // the origin: posts have no public links
	limit   int    // of a message text
	dir     string // where the attachments are downloaded to; empty: nowhere
}

func (p *platform) record(method, format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[method]++
	if format != "" {
		p.log = append(p.log, fmt.Sprintf(format, args...))
	}
}

func (p *platform) history() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.log)
}

// count returns how many times the method was called, successfully or not.
func (p *platform) count(method string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.calls[method]
}

func (p *platform) Parse(_ post.Channel, payloads [][]byte) (post.Content, bool, error) {
	content := post.Content{Ref: "original"}
	if !p.private {
		content.Link = post.LinkText("link", "https://example.test")
	}
	var problems error
	for _, payload := range payloads {
		var n note
		if err := json.Unmarshal(payload, &n); err != nil {
			if _, partial := errors.AsType[*json.UnmarshalTypeError](err); !partial {
				return content, false, err
			}
			problems = err
		}
		if n.Text == "panic" {
			panic("boom")
		}
		content.Text.Append(post.NewRichText(n.Text, nil))
		content.Lost = content.Lost || n.Lost
		for _, name := range n.Media {
			content.Media = append(content.Media, post.Media{ID: name, SourceID: name, Name: name, Kind: post.Image})
		}
	}

	return content, true, problems
}

func (p *platform) Fetch(_ context.Context, m post.Media, _ int64) (post.Attached, error) {
	p.record("fetch", "")
	if p.fetch != nil {
		if err := p.fetch(m.Name); err != nil {
			return post.Attached{}, err
		}
	}

	file := post.Attached{Name: m.Name, SourceID: m.SourceID, Kind: m.Kind}
	if p.dir != "" {
		file.Path = filepath.Join(p.dir, m.Name)
		if err := os.WriteFile(file.Path, nil, 0o600); err != nil {
			return post.Attached{}, err
		}
	}

	return file, nil
}

func (p *platform) CheckSource(context.Context, post.Channel) error { return nil }

func (p *platform) Check(ctx context.Context, channel post.Channel) error {
	p.record("check", "")
	if p.check != nil {
		return p.check(ctx, channel)
	}

	return nil
}

func (p *platform) Accept(m post.Media) error {
	if p.accept != nil {
		return p.accept(m.Name)
	}

	return nil
}

func (p *platform) Limits() (int64, int64) { return math.MaxInt64, math.MaxInt64 }
func (p *platform) HoldsFiles() bool       { return p.holds }

func (p *platform) Upload(_ context.Context, f post.Attached) (post.Upload, error) {
	p.record("upload", "")
	if p.upload != nil {
		if err := p.upload(f.Name); err != nil {
			return post.Upload{}, err
		}
	}

	return post.Upload{Kind: f.Kind, SourceID: f.SourceID, Token: f.Name}, nil
}

func (p *platform) parts(text post.RichText) []string {
	joined := strings.ReplaceAll(string(utf16Decode(text.Units)), "\n\n", " ")
	if p.limit == 0 || joined == "" {
		if joined == "" {
			return nil
		}

		return []string{joined}
	}

	return slices.Collect(func(yield func(string) bool) {
		for chunk := range slices.Chunk([]rune(joined), p.limit) {
			if !yield(string(chunk)) {
				return
			}
		}
	})
}

func (p *platform) Compose(text post.RichText, uploads []post.Upload, _ bool) []post.Message {
	var messages []post.Message
	parts := p.parts(text)
	if len(uploads) > 0 {
		m := post.Message{Media: uploads, Copies: []post.CopyKind{post.CopyCaption}}
		if len(parts) > 0 {
			m.Text, parts = parts[0], parts[1:]
		}
		messages = append(messages, m)
	}

	return append(messages, asMessages(parts)...)
}

func (p *platform) Revise(text post.RichText, captioned, _ bool) (post.Message, []post.Message) {
	var caption post.Message
	parts := p.parts(text)
	if captioned && len(parts) > 0 {
		caption.Text, parts = parts[0], parts[1:]
	}

	return caption, asMessages(parts)
}

func asMessages(parts []string) []post.Message {
	messages := make([]post.Message, len(parts))
	for i, part := range parts {
		messages[i] = post.Message{Text: part, Copies: []post.CopyKind{post.CopyText}}
	}

	return messages
}

func (p *platform) Send(_ context.Context, channel post.Key, m post.Message) ([]string, error) {
	text := m.Text
	for _, u := range m.Media {
		text += "+" + u.Token
	}
	if p.send != nil {
		if err := p.send(channel, text); err != nil {
			p.record("send", "")

			return nil, err
		}
	}
	p.record("send", "send %s %s", channel, text)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids++

	return []string{fmt.Sprintf("copy.%d", p.ids)}, nil
}

func (p *platform) Edit(_ context.Context, _ post.Key, c post.Copy, m post.Message) error {
	if p.edit != nil {
		if err := p.edit(c.ID); err != nil {
			p.record("edit", "")

			return err
		}
	}
	p.record("edit", "edit %s %s", c.ID, m.Text)

	return nil
}

func (p *platform) Delete(_ context.Context, _ post.Key, c post.Copy) error {
	if p.remove != nil {
		if err := p.remove(c.ID); err != nil {
			p.record("delete", "")

			return err
		}
	}
	p.record("delete", "delete %s", c.ID)

	return nil
}

func utf16Decode(units []uint16) []rune {
	runes := make([]rune, len(units))
	for i, unit := range units {
		runes[i] = rune(unit) // the tests stay within the BMP
	}

	return runes
}

var (
	origin = post.Key{Platform: post.Telegram, ID: -100}
	first  = post.Key{Platform: post.MAX, ID: -42}
	second = post.Key{Platform: post.MAX, ID: -43}
	both   = post.Sync{Edits: true, Deletes: true}
)

// bench is a relay with one source on fake platforms.
type bench struct {
	*platform
	db       *store.Store
	src      *Source
	relay    *Relay
	mu       sync.Mutex
	alerts   []string
	alertErr error
}

func newBench(t *testing.T, to ...post.Key) *bench {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	b := &bench{platform: &platform{}, db: db}
	b.src = &Source{Channel: post.Channel{Key: origin, Title: "source"}, Origin: b.platform, Target: b.platform}
	if len(to) == 0 {
		to = []post.Key{first}
	}
	for _, key := range to {
		b.src.To = append(b.src.To, &Destination{Channel: post.Channel{Key: key, Title: key.String()}, Sync: both})
	}
	b.relay = New(db, b.alert)
	b.relay.tick = firstPause // hours of virtual time would take minutes to poll through
	b.resume(t)

	return b
}

// resume is what a start does before posts come.
func (b *bench) resume(t *testing.T) {
	t.Helper()
	if err := Resume(t.Context(), b.db, b.alert, []*Source{b.src}); err != nil {
		t.Fatal(err)
	}
}

func (b *bench) alert(ctx context.Context, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.alertErr != nil {
		return b.alertErr
	}
	b.alerts = append(b.alerts, text)

	return nil
}

func (b *bench) setAlertErr(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.alertErr = err
}

// report is one round of the monitor telling about the past.
func (b *bench) report(t *testing.T, m *Monitor) {
	t.Helper()
	if err := m.report(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (b *bench) alerted() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return slices.Clone(b.alerts)
}

// post queues a post and returns its key.
func (b *bench) post(t *testing.T, n note) string {
	t.Helper()
	key := store.MessageKey(fmt.Sprint(n.ID))
	b.enqueue(t, key, n)

	return key
}

func (b *bench) enqueue(t *testing.T, key string, n note) {
	t.Helper()
	if err := b.db.Enqueue(t.Context(), origin, fmt.Sprint(n.ID), key, n.json(), time.Now()); err != nil {
		t.Fatal(err)
	}
}

// change queues a change of a single message.
func (b *bench) change(t *testing.T, kind string, n note, at int64) {
	t.Helper()
	b.changeIn(t, store.MessageKey(fmt.Sprint(n.ID)), kind, n, at)
}

func (b *bench) changeIn(t *testing.T, group, kind string, n note, at int64) {
	t.Helper()
	event := store.Change{Kind: kind, Mid: fmt.Sprint(n.ID), Group: group, At: at, Message: n.json()}
	if err := b.db.EnqueueChange(t.Context(), origin, event); err != nil {
		t.Fatal(err)
	}
}

// redeliver runs the command with the names of the delivery from the alert.
func (b *bench) redeliver(t *testing.T, alert string) {
	t.Helper()
	if err := b.db.Redeliver(t.Context(), named(t, alert, "source"), named(t, alert, "post"), named(t, alert, "destination")); err != nil {
		t.Fatal(err)
	}
}

// resolve closes the delivery from the alert after its part was found in the channel.
func (b *bench) resolve(t *testing.T, alert, id string) {
	t.Helper()
	if err := b.db.Resolve(t.Context(), named(t, alert, "source"), named(t, alert, "post"), named(t, alert, "destination"), []string{id}); err != nil {
		t.Fatal(err)
	}
}

func named(t *testing.T, alert, name string) string {
	t.Helper()
	found := regexp.MustCompile(name + `=([^\s)]+)`).FindStringSubmatch(alert)
	if found == nil {
		t.Fatalf("no %s in %q", name, alert)
	}

	return found[1]
}

// drain processes what is ready now, as on a shutdown.
func (b *bench) drain(t *testing.T) error {
	t.Helper()
	done := make(chan struct{})
	close(done)

	return b.relay.Run(t.Context(), b.src, done)
}

func (b *bench) mustDrain(t *testing.T) {
	t.Helper()
	if err := b.drain(t); err != nil {
		t.Fatal(err)
	}
}

// start runs the worker in the background until the test ends.
func (b *bench) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := b.relay.Run(ctx, b.src, make(chan struct{})); err != nil {
			t.Errorf("the worker stopped: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
}

func (b *bench) expect(t *testing.T, want ...string) {
	t.Helper()
	if got := b.history(); !slices.Equal(got, want) {
		t.Fatalf("published:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// expectAlerts checks that the alerts contain the texts, one each.
func (b *bench) expectAlerts(t *testing.T, want ...string) {
	t.Helper()
	got := b.alerted()
	if len(got) != len(want) {
		t.Fatalf("alerts %q, want %q", got, want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Fatalf("alert %q, want %q", got[i], want[i])
		}
	}
}

func (b *bench) queued(t *testing.T) string {
	t.Helper()
	var keys []post.Key
	for _, dst := range b.src.To {
		keys = append(keys, dst.Key)
	}
	p, err := b.db.Next(t.Context(), origin, time.Now().Add(store.AlbumWait), keys, keys)
	if err != nil {
		t.Fatal(err)
	}

	return p.Key
}
