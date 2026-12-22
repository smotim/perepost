package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/config"
	"github.com/smotim/perepost/internal/max"
	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/relay"
	"github.com/smotim/perepost/internal/store"
	"github.com/smotim/perepost/internal/telegram"
)

const (
	adminID = 777
	secret  = "0123456789abcdef"
)

// fakeTelegram is a Bot API server with one channel, -100.
type fakeTelegram struct {
	t   *testing.T
	url string
	// slow delays a text on its way to a chat, registered is called when the bot
	// gives its webhook. Both are set before the start.
	slow       func(chat, text string)
	registered func()

	mu       sync.Mutex
	arrived  chan struct{}
	calls    map[string]int // by method
	updates  []string       // not confirmed yet; the ids are consecutive
	first    int64          // id of the first of them
	webhook  string         // what getWebhookInfo answers
	deaf     bool           // the admin has blocked the bot
	sent     []string       // what came to the channel
	messages []string       // what came to the admin
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{t: t, arrived: make(chan struct{}, 1), calls: map[string]int{}, first: 1, webhook: `{"url":""}`}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	f.url = server.URL

	return f
}

// parameters reads a Bot API request in either form.
func parameters(req *http.Request) func(string) string {
	if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		return req.FormValue
	}
	var body map[string]any
	decoder := json.NewDecoder(req.Body)
	decoder.UseNumber()
	_ = decoder.Decode(&body)

	return func(key string) string {
		if value, ok := body[key]; ok {
			return fmt.Sprint(value)
		}

		return ""
	}
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	param := parameters(req)
	method := path.Base(req.URL.Path)
	f.mu.Lock()
	f.calls[method]++
	f.mu.Unlock()
	if method == "getUpdates" {
		offset, _ := strconv.ParseInt(param("offset"), 10, 64)
		fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, f.poll(req.Context(), offset))

		return
	}
	if method == "sendMessage" && f.slow != nil {
		f.slow(param("chat_id"), param("text"))
	}
	if method == "setWebhook" && f.registered != nil {
		f.registered()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	result := "true"
	switch method {
	case "getMe":
		result = `{"id":123,"is_bot":true,"first_name":"perepost"}`
	case "getChat":
		result = `{"id":-100,"type":"channel","title":"News"}`
	case "getChatMember":
		result = `{"status":"administrator","can_post_messages":true}`
	case "getWebhookInfo":
		result = f.webhook
	case "setWebhook":
		f.webhook = fmt.Sprintf(`{"url":%q,"allowed_updates":%s}`, param("url"), param("allowed_updates"))
	case "sendMessage":
		if param("chat_id") == strconv.Itoa(adminID) {
			if f.deaf {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`)

				return
			}
			f.messages = append(f.messages, param("text"))
		} else {
			f.sent = append(f.sent, param("chat_id")+" "+param("text"))
		}
		result = fmt.Sprintf(`{"message_id":%d}`, 1000+len(f.sent))
	case "sendMediaGroup":
		f.sent = append(f.sent, param("chat_id")+" "+album(f.t, req))
		result = `[{"message_id":2001},{"message_id":2002}]`
	default:
		f.t.Errorf("unexpected %s", method)
	}
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
}

// album renders an uploaded album: the kinds with their contents, then the caption.
func album(t *testing.T, req *http.Request) string {
	var parts []struct{ Type, Media, Caption string }
	if err := json.Unmarshal([]byte(req.FormValue("media")), &parts); err != nil {
		t.Error(err)

		return ""
	}
	var out []string
	for _, part := range parts {
		file, _, err := req.FormFile(strings.TrimPrefix(part.Media, "attach://"))
		if err != nil {
			t.Error(err)

			continue
		}
		data, err := io.ReadAll(file)
		if err != nil {
			t.Error(err)
		}
		out = append(out, fmt.Sprintf("%s=%x", part.Type, data))
	}

	return strings.Join(out, " ") + " " + parts[0].Caption
}

func (f *fakeTelegram) poll(ctx context.Context, offset int64) string {
	f.mu.Lock()
	for ; offset > f.first && len(f.updates) > 0; f.first++ {
		f.updates = f.updates[1:]
	}
	pending := strings.Join(f.updates, ",")
	f.mu.Unlock()
	if pending == "" {
		select {
		case <-ctx.Done():
		case <-f.arrived: // the next request takes it
		case <-time.After(time.Second):
		}
	}

	return pending
}

// publish adds a post to the channel.
func (f *fakeTelegram) publish(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, telegramPost(f.first+int64(len(f.updates)), text))
	select {
	case f.arrived <- struct{}{}:
	default:
	}
}

func telegramPost(id int64, text string) string {
	return fmt.Sprintf(`{"update_id":%d,"channel_post":{"message_id":%d,"chat":{"id":-100,"type":"channel","title":"News"},"text":%q}}`, id, id, text)
}

func (f *fakeTelegram) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls[method]
}

func (f *fakeTelegram) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.sent)
}

func (f *fakeTelegram) alerts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.messages)
}

// fakeMax is a MAX API server. Channels are found by the names in chats.
type fakeMax struct {
	t   *testing.T
	url string

	mu            sync.Mutex
	down          bool
	chats         map[string]int64
	calls         map[string]int // by path
	subscribed    int            // how many times the bot has subscribed
	subscriptions []map[string]any
	sent          []string
}

func newFakeMax(t *testing.T) *fakeMax {
	t.Helper()
	f := &fakeMax{t: t, chats: map[string]int64{"-42": -42}, calls: map[string]int{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	f.url = server.URL

	return f
}

func (f *fakeMax) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[req.URL.Path]++
	name, isChat := strings.CutPrefix(req.URL.Path, "/chats/")
	switch {
	case f.down:
		w.WriteHeader(http.StatusServiceUnavailable)
	case strings.HasSuffix(name, "/members/me"):
		fmt.Fprint(w, `{"is_owner":true}`)
	case isChat:
		id, ok := f.chats[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":"chat.not.found","message":"Chat not found"}`)

			return
		}
		fmt.Fprintf(w, `{"chat_id":%d,"type":"channel","title":"Новости"}`, id)
	case req.URL.Path == "/subscriptions" && req.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"subscriptions": f.subscriptions})
	case req.URL.Path == "/subscriptions":
		var subscription map[string]any
		if err := json.NewDecoder(req.Body).Decode(&subscription); err != nil {
			f.t.Error(err)
		}
		f.subscribed++
		f.subscriptions = slices.DeleteFunc(f.subscriptions, func(old map[string]any) bool { return old["url"] == subscription["url"] })
		f.subscriptions = append(f.subscriptions, subscription)
		fmt.Fprint(w, `{"success":true}`)
	case req.URL.Path == "/messages" && req.Method == http.MethodPost:
		var message struct{ Text string }
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			f.t.Error(err)
		}
		f.sent = append(f.sent, req.URL.Query().Get("chat_id")+" "+message.Text)
		fmt.Fprintf(w, `{"message":{"body":{"mid":"copy.%d"}}}`, len(f.sent))
	default:
		f.t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
	}
}

func (f *fakeMax) posts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.sent)
}

// expectSubscription checks the only subscription and how many requests it took.
func (f *fakeMax) expectSubscription(secret string, requests int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.subscriptions) != 1 || f.subscriptions[0]["secret"] != secret || f.subscribed != requests {
		f.t.Fatalf("subscriptions %v after %d requests, want one with %q after %d", f.subscriptions, f.subscribed, secret, requests)
	}
}

func (f *fakeMax) called(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls[path]
}

// drop removes the subscriptions like MAX does after eight hours of failures.
func (f *fakeMax) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscriptions = nil
}

// bench is a service between fake platforms.
type bench struct {
	*testing.T
	telegram *fakeTelegram
	max      *fakeMax
	service  *service
}

func bothWays() []config.Route {
	return []config.Route{
		{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{"-42"}},
		{Origin: post.MAX, From: config.Refs{"-42"}, To: config.Refs{"@news"}},
	}
}

func newBench(t *testing.T, routes []config.Route) *bench {
	t.Helper()
	b := &bench{T: t, telegram: newFakeTelegram(t), max: newFakeMax(t)}
	b.service = &service{
		cfg: config.Config{
			AdminID: adminID, Listen: "127.0.0.1:0", Routes: routes,
			MAX: config.Webhook{URL: "https://bot.example.test/perepost/max", Secret: secret},
		},
		db: testStore(t),
	}
	b.connect(nil)

	return b
}

// connect creates the clients of the fake platforms.
func (b *bench) connect(media *http.Client) {
	b.Helper()
	tg, err := telegram.New("123:token", telegram.Options{LocalURL: b.telegram.url})
	if err != nil {
		b.Fatal(err)
	}
	mx, err := max.New("token", max.Options{BaseURL: b.max.url, MediaDir: b.TempDir(), Media: media})
	if err != nil {
		b.Fatal(err)
	}
	b.service.telegram, b.service.max = tg, mx
}

// start runs the service and returns once the admin knows that it works.
func (b *bench) start(ctx context.Context, stopSignals func()) <-chan error {
	b.Helper()
	before := len(b.telegram.alerts())
	result := make(chan error, 1)
	go func() { result <- b.service.run(ctx, stopSignals) }()
	b.eventually("the start", func() bool {
		return slices.ContainsFunc(b.telegram.alerts()[before:], func(text string) bool { return strings.Contains(text, "запущен") })
	})

	return result
}

// launch starts the service and returns a function that stops it like a signal does.
func (b *bench) launch() (stop func() error) {
	b.Helper()
	ctx, cancel := context.WithCancel(b.Context())
	result := b.start(ctx, func() {})
	stop = sync.OnceValue(func() error {
		cancel()

		return <-result
	})
	b.Cleanup(func() { _ = stop() })

	return stop
}

func (b *bench) eventually(what string, ok func() bool) {
	b.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			b.Fatalf("no sign of %s: Telegram got %q, MAX got %q, the admin got %q", what, b.telegram.posts(), b.max.posts(), b.telegram.alerts())
		}
	}
}

// deliver sends an update to the webhook the way a platform does.
func (b *bench) deliver(path, header, body string, want int) {
	b.Helper()
	req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "http://"+b.service.server.Addr+path, strings.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set(header, secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		b.Fatalf("webhook status %d, want %d", resp.StatusCode, want)
	}
}

func (b *bench) deliverMax(mid, text string, want int, attachments ...string) {
	b.Helper()
	b.deliver("/perepost/max", "X-Max-Bot-Api-Secret", fmt.Sprintf(`{"update_type":"message_created","message":{
		"recipient":{"chat_type":"channel","chat_id":-42},"body":{"mid":%q,"text":%q,"attachments":[%s]}}}`, mid, text, strings.Join(attachments, ",")), want)
}

func (b *bench) expect(what string, got func() []string, want ...string) {
	b.Helper()
	b.eventually(what, func() bool { return len(got()) >= len(want) })
	if list := got(); !slices.Equal(list, want) {
		b.Fatalf("%s: %q, want %q", what, list, want)
	}
}

func TestRelaysBothWaysWithoutEchoes(t *testing.T) {
	for name, webhook := range map[string]config.Webhook{
		"polling": {},
		"webhook": {URL: "https://bot.example.test/perepost/telegram", Secret: secret},
	} {
		t.Run(name, func(t *testing.T) {
			var beats atomic.Int32
			heartbeat := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { beats.Add(1) }))
			t.Cleanup(heartbeat.Close)
			b := newBench(t, bothWays())
			b.service.cfg.Telegram, b.service.cfg.Heartbeat = webhook, heartbeat.URL
			stop := b.launch()

			if webhook.URL == "" {
				b.telegram.publish("из Telegram")
			} else {
				b.deliver("/perepost/telegram", "X-Telegram-Bot-Api-Secret-Token", telegramPost(1, "из Telegram"), http.StatusOK)
			}
			b.expect("the copy in MAX", b.max.posts, "-42 из Telegram")
			b.deliverMax("copy.1", "из Telegram", http.StatusOK) // MAX reports every post in the channel, even the bot's own
			b.deliverMax("mid.1", "из MAX", http.StatusOK)
			b.expect("the copy in Telegram", b.telegram.posts, "-100 из MAX")
			b.deliver("/", "X-Max-Bot-Api-Secret", "{}", http.StatusNotFound)

			// The checks of both real platforms pass.
			b.eventually("the heartbeat", func() bool { return beats.Load() == 1 })
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			b.expect("nothing else in MAX", b.max.posts, "-42 из Telegram")
			if alerts := b.telegram.alerts(); len(alerts) != 1 || !strings.Contains(alerts[0], "Telegram «News» → MAX «Новости»\nMAX «Новости» → Telegram «News»") {
				t.Errorf("the admin got %q", alerts)
			}
		})
	}
}

// From Telegram alone the bot works without a domain.
func TestRelaysFromTelegramOnly(t *testing.T) {
	b := newBench(t, bothWays()[:1])
	b.service.cfg.MAX = config.Webhook{}
	stop := b.launch()
	b.telegram.publish("из Telegram")
	b.expect("the copy in MAX", b.max.posts, "-42 из Telegram")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if b.service.server != nil || b.max.called("/subscriptions") != 0 || check(t, b.service, "max intake") != nil {
		t.Error("nothing arrives by webhook")
	}
	if check(t, b.service, "telegram intake") == nil || check(t, b.service, "telegram polling") == nil {
		t.Error("the intake is not watched")
	}
	if alerts := b.telegram.alerts(); len(alerts) != 1 {
		t.Errorf("the admin got %q", alerts)
	}
}

// Another program may be receiving the updates of the Telegram bot.
func TestRelaysFromMaxOnly(t *testing.T) {
	b := newBench(t, bothWays()[1:])
	stop := b.launch()
	b.deliverMax("mid.1", "из MAX", http.StatusOK)
	b.expect("the copy in Telegram", b.telegram.posts, "-100 из MAX")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"getUpdates", "getWebhookInfo", "setWebhook", "deleteWebhook"} {
		if n := b.telegram.called(method); n != 0 {
			t.Errorf("%d calls of %s", n, method)
		}
	}
	if check(t, b.service, "telegram intake") != nil || check(t, b.service, "telegram polling") != nil {
		t.Error("nothing arrives from Telegram")
	}
	if check(t, b.service, "max intake") == nil {
		t.Error("the intake is not watched")
	}
	if alerts := b.telegram.alerts(); len(alerts) != 1 {
		t.Errorf("the admin got %q", alerts)
	}
}

func TestRelaysAnAlbumWithItsFiles(t *testing.T) {
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	video := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = w.Write(map[string][]byte{"/photo": photo.Bytes(), "/video": video}[req.URL.Path])
	}))
	t.Cleanup(cdn.Close)
	b := newBench(t, bothWays())
	b.connect(cdn.Client())
	stop := b.launch()

	for range 2 { // MAX repeats an update whose answer was lost
		b.deliverMax("mid.1", "🙂 подпись", http.StatusOK,
			fmt.Sprintf(`{"type":"image","payload":{"url":"%s/photo"}}`, cdn.URL), fmt.Sprintf(`{"type":"video","payload":{"url":"%s/video"}}`, cdn.URL))
	}
	want := fmt.Sprintf("-100 photo=%x video=%x 🙂 подпись", photo.Bytes(), video)
	b.expect("the album", b.telegram.posts, want)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	b.expect("one album", b.telegram.posts, want)
}

func TestStopDeliversWhatWasReceived(t *testing.T) {
	b := newBench(t, bothWays())
	stop := b.launch()
	for i := range 3 {
		b.deliverMax(fmt.Sprintf("mid.%d", i), fmt.Sprintf("пост %d", i), http.StatusOK)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	b.expect("every post", b.telegram.posts, "-100 пост 0", "-100 пост 1", "-100 пост 2")
}

func TestStopBeforeTheStartIsNotAFailure(t *testing.T) {
	b := newBench(t, bothWays())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.service.run(ctx, func() {}); err != nil {
		t.Fatal(err)
	}
	if alerts := b.telegram.alerts(); len(alerts) != 0 {
		t.Errorf("the admin got %q", alerts)
	}
}

// The platforms go on sending posts to a service that cannot take them: it must
// stop and say so.
func TestBrokenIntakeStopsTheService(t *testing.T) {
	for name, tc := range map[string]struct {
		fail func(b *bench, path string)
		want string
	}{
		"the server": {func(b *bench, _ string) {
			b.service.fail(errors.New("accept: too many open files"))
			b.service.fail(errors.New("a consequence"))
		}, "too many open files"},
		"a post is not saved": {func(b *bench, path string) {
			db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			// Everything else still works, like on a disk that is almost full.
			if _, err := db.ExecContext(b.Context(), `CREATE TRIGGER full BEFORE INSERT ON inbox BEGIN SELECT RAISE(FAIL, 'disk is full'); END`); err != nil {
				b.Fatal(err)
			}
			b.deliverMax("mid.1", "пост", http.StatusServiceUnavailable)
		}, "хранилище: constraint failed: disk is full"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, bothWays())
			path := filepath.Join(t.TempDir(), "queue.sqlite")
			b.service.db = openStore(t, path)
			stopped := false
			result := b.start(t.Context(), func() { stopped = true })
			tc.fail(b, path)
			if err := <-result; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
			if !stopped {
				t.Error("a signal during the drain must stop the process")
			}
			if alerts := b.telegram.alerts(); len(alerts) != 2 || !strings.Contains(alerts[1], "остановлен: ") || !strings.Contains(alerts[1], tc.want) {
				t.Errorf("the admin got %q", alerts)
			}
		})
	}
}

func TestFailedStartIsToldOnce(t *testing.T) {
	b := newBench(t, bothWays())
	b.max.down = true
	for range 2 { // the supervisor restarts the bot
		if err := b.service.run(t.Context(), func() {}); err == nil {
			t.Fatal("started without MAX")
		}
	}
	if alerts := b.telegram.alerts(); len(alerts) != 1 || !strings.Contains(alerts[0], "не запускается") {
		t.Fatalf("the admin got %q", alerts)
	}
	b.max.mu.Lock()
	b.max.down = false
	b.max.mu.Unlock()
	if err := b.launch()(); err != nil {
		t.Fatal(err)
	}
	if note, err := b.service.db.Note(t.Context(), startNote); err != nil || note != "" {
		t.Errorf("the next failure would not be told: %q, %v", note, err)
	}
}

func TestFailedStartIsToldAgainOnlyForAnotherReason(t *testing.T) {
	b := newBench(t, bothWays())
	tell := func(reason string, want int) {
		t.Helper()
		b.service.tellFailedStart(t.Context(), errors.New(reason))
		if alerts := b.telegram.alerts(); len(alerts) != want {
			t.Fatalf("after %q the admin got %q, want %d messages", reason, alerts, want)
		}
	}
	b.telegram.deaf = true
	tell("read tcp 10.0.0.2:41234->1.2.3.4:443: i/o timeout", 0)
	b.telegram.mu.Lock()
	b.telegram.deaf = false
	b.telegram.mu.Unlock()
	tell("read tcp 10.0.0.2:41235->1.2.3.4:443: i/o timeout", 1) // the first one did not get through
	tell("read tcp 10.0.0.2:41236->1.2.3.4:443: i/o timeout", 1)
	tell("у бота MAX подписка на другой адрес", 2)
	for range 2 { // the reasons can alternate
		tell("read tcp 10.0.0.2:41237->1.2.3.4:443: i/o timeout", 2)
		tell("у бота MAX подписка на другой адрес", 2)
	}
}

// A post that comes as soon as Telegram knows the address is new, even if the
// bot has not finished starting. The one that has been waiting is not for the
// channel just added.
func TestNewChannelGetsOnlyThePostsThatComeAfterTheStart(t *testing.T) {
	b := newBench(t, bothWays()[:1])
	b.service.cfg.Telegram = config.Webhook{URL: "https://bot.example.test/perepost/telegram", Secret: secret}
	if err := b.launch()(); err != nil {
		t.Fatal(err)
	}
	source := post.Key{Platform: post.Telegram, ID: -100}
	if err := b.service.db.Enqueue(t.Context(), source, "1", store.MessageKey("1"), []byte(`{"message_id":1,"text":"старый"}`), time.Now()); err != nil {
		t.Fatal(err)
	}

	b.max.chats["-43"] = -43
	b.service.cfg.Routes[0].To = config.Refs{"-42", "-43"}
	b.telegram.registered = func() {
		b.deliver("/perepost/telegram", "X-Telegram-Bot-Api-Secret-Token", telegramPost(2, "новый"), http.StatusOK)
	}
	b.launch()
	b.expect("the posts", b.max.posts, "-42 старый", "-42 новый", "-43 новый")
}

func TestMissingChannelDoesNotStopTheOthers(t *testing.T) {
	b := newBench(t, append(bothWays(), config.Route{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{"partner"}}))
	stop := b.launch()
	b.eventually("the report", func() bool { return len(b.telegram.alerts()) == 2 })
	if alerts := b.telegram.alerts(); !strings.Contains(alerts[1], `канал MAX "partner" не найден`) {
		t.Fatalf("the admin got %q", alerts)
	}
	b.telegram.publish("пост")
	b.expect("the copy in the other channel", b.max.posts, "-42 пост")
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// A missing channel can appear while a long video is on its way: the reload
// waits for it, and posts are received meanwhile.
func TestAppearedChannelRestartsTheService(t *testing.T) {
	broken := errors.New("accept: too many open files")
	for name, tc := range map[string]struct {
		interrupt func(b *bench, signal func())
		want      error
	}{
		"reload":      {func(*bench, func()) {}, errReload},
		"stop signal": {func(_ *bench, signal func()) { signal() }, nil},
		"failure":     {func(b *bench, _ func()) { b.service.fail(broken) }, broken},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, append(bothWays(), config.Route{Origin: post.Telegram, From: config.Refs{"@news"}, To: config.Refs{"partner"}}))
			sending, released := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(released) })
			defer release()
			b.telegram.slow = func(_, text string) {
				switch {
				case text == "долгий пост":
					close(sending) // panics if the post is sent twice
					<-released
				case strings.Contains(text, "запущен"):
					select { // the first health check comes after this message
					case <-sending:
					case <-released:
					}
				}
			}
			ctx, signal := context.WithCancel(t.Context())
			defer signal()
			stopped := false
			result := make(chan error, 1)
			go func() { result <- b.service.run(ctx, func() { stopped = true }) }()
			b.eventually("the start without the channel", func() bool {
				b.max.mu.Lock()
				defer b.max.mu.Unlock()
				if b.max.subscribed == 0 {
					return false
				}
				b.max.chats["partner"] = -43

				return true
			})
			b.deliverMax("mid.1", "долгий пост", http.StatusOK)
			b.eventually("the health check", func() bool { return b.max.called("/chats/partner") > 1 })
			b.deliverMax("mid.2", "второй пост", http.StatusOK)
			tc.interrupt(b, signal)
			select {
			case err := <-result:
				t.Fatalf("did not wait for the post: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			release()
			if err := <-result; !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if stopped == errors.Is(tc.want, errReload) {
				t.Error("signals must be handled after a reload, and only then")
			}
			b.launch()
			b.expect("both posts", b.telegram.posts, "-100 долгий пост", "-100 второй пост")
		})
	}
}

func check(t *testing.T, s *service, name string) *relay.Check {
	t.Helper()
	checks := s.checks(func() {})
	if at := slices.IndexFunc(checks, func(c relay.Check) bool { return c.Name == name }); at >= 0 {
		return &checks[at]
	}

	return nil
}

func TestMaxSubscriptionIsKept(t *testing.T) {
	b := newBench(t, bothWays())
	t.Cleanup(b.service.close)
	start := func() {
		t.Helper()
		b.service.close()
		if err := b.service.start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	checkUp := func() {
		t.Helper()
		if err := check(t, b.service, "max intake").Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(secret string, requests, alerts int) {
		t.Helper()
		b.max.expectSubscription(secret, requests)
		got := b.telegram.alerts()
		if len(got) != alerts || slices.ContainsFunc(got, func(text string) bool { return !strings.Contains(text, "подписка восстановлена") }) {
			t.Fatalf("the admin got %q, want %d messages", got, alerts)
		}
	}
	start()
	checkUp()
	start()
	expect(secret, 1, 0)

	b.max.drop() // the bot was running, but MAX could not reach it
	checkUp()
	checkUp()
	expect(secret, 2, 1)

	b.max.drop() // the bot was down
	start()
	checkUp()
	expect(secret, 3, 2)

	// MAX does not show the secret: with the old one every post would be refused.
	const changed = "fedcba9876543210"
	b.service.cfg.MAX.Secret = changed
	start()
	checkUp()
	start()
	expect(changed, 4, 2)
}

func TestTelegramErrorsOfTheDowntimeAreNotReported(t *testing.T) {
	b := newBench(t, bothWays())
	b.service.cfg.Telegram = config.Webhook{URL: "https://bot.example.test/perepost/telegram", Secret: secret}
	t.Cleanup(b.service.close)
	if err := b.service.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	intake := check(t, b.service, "telegram intake")
	for _, tc := range []struct {
		name   string
		failed time.Time
		want   string
	}{
		{"while the bot was down", time.Now().Add(-time.Minute), ""},
		{"after the start", time.Now().Add(time.Second), "Connection refused"},
	} {
		b.telegram.mu.Lock()
		b.telegram.webhook = fmt.Sprintf(`{"url":%q,"allowed_updates":["channel_post"],"pending_update_count":1,"last_error_date":%d,"last_error_message":"Connection refused"}`,
			b.service.cfg.Telegram.URL, tc.failed.Unix())
		b.telegram.mu.Unlock()
		if err := intake.Run(t.Context()); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestPollingIsWatchedOnlyWhenItIsUsed(t *testing.T) {
	s := &service{db: testStore(t), fromTelegram: intake{sources: map[int64]post.Sync{-100: {}}}}
	polling := check(t, s, "telegram polling")
	s.lastPoll.Store(time.Now().Add(-2*relay.HealthInterval - time.Second).UnixNano())
	if err := polling.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "не отвечает") {
		t.Errorf("stalled: %v", err)
	}
	s.lastPoll.Store(time.Now().UnixNano())
	if err := polling.Run(t.Context()); err != nil {
		t.Errorf("recovered: %v", err)
	}
	s.fromTelegram.URL = "https://bot.example.test/perepost/telegram"
	if check(t, s, "telegram polling") != nil {
		t.Error("a webhook needs no polling")
	}
}

func TestAlert(t *testing.T) {
	b := newBench(t, nil)
	if err := b.service.alert(t.Context(), strings.Repeat("я", 5000)); err != nil {
		t.Fatal(err)
	}
	if alerts := b.telegram.alerts(); len(alerts) != 1 || alerts[0] != "perepost: "+strings.Repeat("я", 3000)+"…\nЦеликом есть в журнале." {
		t.Fatalf("the admin got %d messages", len(alerts))
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := b.service.alert(canceled, "false alarm on shutdown"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	b.service.cfg.AdminID = 0
	if err := b.service.alert(t.Context(), "nobody to tell"); err != nil {
		t.Error(err)
	}
	if alerts := b.telegram.alerts(); len(alerts) != 1 {
		t.Errorf("unexpected %q", alerts[1:])
	}
}

func TestRecoveryCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	t.Setenv("STATE_FILE", path)
	source, destination := post.Key{Platform: post.Telegram, ID: -100}, post.Key{Platform: post.MAX, ID: -42}
	key := store.MessageKey("8")
	args := []string{source.String(), key, destination.String()}

	for name, run := range map[string]func() error{
		"redeliver without a destination": func() error { return redeliverPost(args[:2]) },
		"redeliver with ids":              func() error { return redeliverPost(append(slices.Clone(args), "1")) },
		"resolve without ids":             func() error { return resolveDelivery(args) },
		"resolve with none and an id":     func() error { return resolveDelivery(append(slices.Clone(args), "none", "1")) },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "укажите SOURCE POST DESTINATION") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrong arguments must not touch the database: %v", err)
	}

	// queued tells whether the post waits for its destination.
	queued := func(settle func(*store.Store)) bool {
		t.Helper()
		db, err := store.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		settle(db)
		to := []post.Key{destination}
		p, err := db.Next(t.Context(), source, time.Now(), to, to)
		if err != nil {
			t.Fatal(err)
		}

		return p.Found()
	}
	if queued(func(db *store.Store) {
		if err := db.Enqueue(t.Context(), source, "8", key, []byte("post"), time.Now()); err != nil {
			t.Fatal(err)
		}
		to := []post.Key{destination}
		p, err := db.Next(t.Context(), source, time.Now(), to, to)
		if err != nil {
			t.Fatal(err)
		}
		d := store.Delivery{Store: db, Source: source, Post: key, Destination: destination}
		if err := d.Finish(t.Context(), store.Failed); err != nil {
			t.Fatal(err)
		}
		if err := db.Complete(t.Context(), source, p); err != nil {
			t.Fatal(err)
		}
	}) {
		t.Fatal("a failed post stayed in the queue")
	}
	if err := redeliverPost(args); err != nil {
		t.Fatal(err)
	}
	nothing := func(*store.Store) {}
	if !queued(nothing) {
		t.Fatal("the post did not return to the queue")
	}
	for _, ids := range [][]string{{"none"}, {"mid.1", "mid.2"}} {
		if err := resolveDelivery(append(slices.Clone(args), ids...)); err != nil {
			t.Fatal(err)
		}
	}
	if err := redeliverPost([]string{args[0], "message:9", args[2]}); err == nil {
		t.Error("redelivered a post nobody knows")
	}

	// The named messages are copies now: they must not be sent back.
	db := openStore(t, path)
	for mid, isCopy := range map[string]bool{"mid.1": true, "mid.2": true, "none": false} {
		if err := db.Enqueue(t.Context(), destination, mid, store.MessageKey(mid), []byte("post"), time.Now()); err != nil {
			t.Fatal(err)
		}
		to := []post.Key{source}
		p, err := db.Next(t.Context(), destination, time.Now(), to, to)
		if err != nil || !p.Found() || (len(p.Payloads) == 0) != isCopy {
			t.Errorf("%s: %d payloads, %v", mid, len(p.Payloads), err)
		}
		if err := db.Complete(t.Context(), destination, p); err != nil {
			t.Fatal(err)
		}
	}
}
