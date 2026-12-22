package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

var destination = []post.Key{{Platform: post.MAX, ID: -42}}

func testStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	return db
}

// take returns the next queued post and removes it from the queue.
func take(t *testing.T, db *store.Store, source post.Key) store.Pending {
	t.Helper()
	p, err := db.Next(t.Context(), source, time.Now().Add(store.AlbumWait), destination, destination)
	if err != nil {
		t.Fatal(err)
	}
	if p.Found() {
		if err := db.Complete(t.Context(), source, p); err != nil {
			t.Fatal(err)
		}
	}

	return p
}

func submit(t *testing.T, hook http.Handler, secret, body string, want int) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	res := httptest.NewRecorder()
	hook.ServeHTTP(res, req)
	if res.Code != want {
		t.Fatalf("webhook status %d, want %d", res.Code, want)
	}
}

func TestWebhookQueuesEveryPostOfAKnownChannelOnce(t *testing.T) {
	db := testStore(t)
	other := post.Key{Platform: post.Telegram, ID: -101}
	hook := Webhook("secret", db, map[int64]post.Sync{channel.ID: {Edits: true}, other.ID: {}},
		func(err error) { t.Errorf("not saved: %v", err) })
	const message = `{"update_id":%d,"%s":{"message_id":8,"edit_date":100,"chat":{"id":%d,"type":"channel"},"text":"text"%s}}`
	submit(t, hook, "wrong", "{}", http.StatusUnauthorized)
	submit(t, hook, "secret", "{", http.StatusBadRequest)
	submit(t, hook, "secret", `{"update_id":1,"channel_post":{"chat":{"id":-100}}}`, http.StatusBadRequest)
	submit(t, hook, "secret", `{"update_id":2,"message":{"message_id":1}}`, http.StatusOK)
	for range 2 { // Telegram repeats an update whose answer was lost
		submit(t, hook, "secret", fmt.Sprintf(message, 21, "channel_post", channel.ID, ""), http.StatusOK)
		submit(t, hook, "secret", fmt.Sprintf(message, 22, "edited_channel_post", channel.ID, ""), http.StatusOK)
	}
	submit(t, hook, "secret", fmt.Sprintf(message, 23, "channel_post", other.ID, `,"media_group_id":"a"`), http.StatusOK)
	submit(t, hook, "secret", fmt.Sprintf(message, 24, "edited_channel_post", other.ID, ""), http.StatusOK) // edits are off here
	submit(t, hook, "secret", fmt.Sprintf(message, 25, "channel_post", -999, ""), http.StatusOK)            // a channel outside the routes

	if p := take(t, db, channel.Key); p.Key != "message:8" || len(p.Payloads) != 1 {
		t.Fatalf("post: %+v", p)
	}
	p := take(t, db, channel.Key)
	var event store.Change
	if !p.IsChange() || json.Unmarshal(p.Payloads[0], &event) != nil || event.Root() != "message:8" || event.At != 100 || event.Sequence != 22 {
		t.Fatalf("edit: %+v, %+v", p, event)
	}
	if p := take(t, db, other); p.Key != "album:a" {
		t.Fatalf("album: %+v", p)
	}
	for _, source := range []post.Key{channel.Key, other, {Platform: post.Telegram, ID: -999}} {
		if p := take(t, db, source); p.Found() {
			t.Fatalf("unexpected in the queue of %s: %+v", source, p)
		}
	}
}

func TestPollAcknowledgesOnlyAfterPersisting(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db := testStore(t)
	c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
		var payload struct {
			Offset  int64    `json:"offset"`
			Allowed []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || method != "getUpdates" || len(payload.Allowed) != 1 {
			t.Errorf("%s: %+v, %v", method, payload, err)
		}
		switch payload.Offset {
		case 0:
			fmt.Fprint(w, `{"ok":true,"result":[{"update_id":42,"channel_post":{"message_id":8,"chat":{"id":-100,"type":"channel"},"text":"example"}}]}`)
		case 43:
			if p := take(t, db, channel.Key); p.Key != "message:8" {
				t.Errorf("acknowledged before persisting: %+v", p)
			}
			cancel()
		default:
			t.Errorf("unexpected offset %d", payload.Offset)
			cancel()
		}
	})
	var lastPoll atomic.Int64
	if err := c.Poll(ctx, db, map[int64]post.Sync{channel.ID: {}}, Events(post.Sync{}), &lastPoll); err != nil {
		t.Fatal(err)
	}
}

// An update that cannot be read is skipped. After an empty answer the offset is
// forgotten: in a quiet week Telegram may start with a new random id.
func TestPollFollowsTheIDsOfTelegram(t *testing.T) {
	const message = `{"update_id":%d,"channel_post":{"message_id":%d,"chat":{"id":-100,"type":"channel"},"text":"post"}}`
	steps := []struct {
		offset  int64
		updates string
	}{
		{0, fmt.Sprintf(message, 900, 8) + `,{"update_id":901,"channel_post":{"chat":{"id":-100}}}`},
		{902, ""},
		{0, fmt.Sprintf(message, 17, 9)},
		{18, ""},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := testClient(t, func(w http.ResponseWriter, _ string, req *http.Request) {
		var payload struct {
			Offset int64 `json:"offset"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Offset != steps[0].offset {
			t.Errorf("offset %d instead of %d, %v", payload.Offset, steps[0].offset, err)
		}
		if len(steps) == 1 {
			cancel()

			return
		}
		fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, steps[0].updates)
		steps = steps[1:]
	})
	db := testStore(t)
	if err := c.Poll(ctx, db, map[int64]post.Sync{channel.ID: {}}, Events(post.Sync{}), new(atomic.Int64)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"message:8", "message:9"} {
		if p := take(t, db, channel.Key); p.Key != want {
			t.Fatalf("got %+v, want %s", p, want)
		}
	}
}

// The next request would confirm a post that is not in the queue.
func TestPollStopsWhenAPostCannotBeSaved(t *testing.T) {
	polled := 0
	c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) {
		if polled++; polled > 1 {
			t.Error("the lost post is confirmed")
		}
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":42,"channel_post":{"message_id":8,"chat":{"id":-100,"type":"channel"},"text":"post"}}]}`)
	})
	db := testStore(t)
	db.Close()
	err := c.Poll(t.Context(), db, map[int64]post.Sync{channel.ID: {}}, Events(post.Sync{}), new(atomic.Int64))
	if _, broken := errors.AsType[*store.Failure](err); !broken {
		t.Fatalf("got %v", err)
	}
}

func TestPollingProgressRequiresSuccessfulResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		progress   bool
	}{
		{"empty batch", `{"ok":true,"result":[]}`, http.StatusOK, true},
		{"conflicting poller", `{"ok":false,"error_code":409,"description":"another getUpdates request"}`, http.StatusConflict, false},
		{"malformed response", `{"ok":true,"result":`, http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var lastPoll atomic.Int64
				initial := time.Now().Add(-time.Hour).UnixNano()
				lastPoll.Store(initial)
				calls := 0
				c := &Client{baseURL: "https://telegram.test", token: "token", http: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						_ = req.Body.Close()
						if calls++; calls == 2 {
							cancel()

							return nil, ctx.Err()
						}

						return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}, nil
					}),
				}}
				if err := c.Poll(ctx, nil, nil, Events(post.Sync{}), &lastPoll); err != nil {
					t.Fatal(err)
				}
				if calls != 2 {
					t.Fatalf("poll did not continue: calls=%d", calls)
				}
				if advanced := lastPoll.Load() > initial; advanced != tc.progress {
					t.Fatalf("poll progress=%t, want %t", advanced, tc.progress)
				}
			})
		})
	}
}

func TestRegisterKeepsPendingUpdatesAndRefusesAnotherURL(t *testing.T) {
	const address = "https://example.test/perepost/telegram"
	var mu sync.Mutex
	registered := ""
	var configured map[string]string
	c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if method == "getWebhookInfo" {
			fmt.Fprintf(w, `{"ok":true,"result":{"url":%q}}`, registered)

			return
		}
		if err := req.ParseMultipartForm(1024); err != nil || method != "setWebhook" {
			t.Errorf("%s: %v", method, err)
		}
		configured = map[string]string{}
		for _, key := range []string{"url", "allowed_updates", "drop_pending_updates", "secret_token", "max_connections"} {
			configured[key] = req.FormValue(key)
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	events := Events(post.Sync{Edits: true})
	if err := c.Register(t.Context(), address, "secret", events); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	want := map[string]string{"url": address, "allowed_updates": `["channel_post","edited_channel_post"]`, "drop_pending_updates": "", "secret_token": "secret", "max_connections": "1"}
	if !maps.Equal(configured, want) {
		t.Errorf("registration params=%v, want %v", configured, want)
	}
	registered, configured = "https://example.test/foreign", nil
	mu.Unlock()
	for _, own := range []string{address, ""} { // with a webhook and with polling
		if err := c.Register(t.Context(), own, "secret", events); err == nil {
			t.Fatal("another webhook should be preserved")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if configured != nil {
		t.Fatalf("foreign webhook was modified: %v", configured)
	}
}

func TestCheckIntake(t *testing.T) {
	const address = "https://our.example.test/webhook"
	events := Events(post.Sync{})
	hook := func(url string, pending int, failed time.Duration) string {
		return fmt.Sprintf(`{"url":%q,"allowed_updates":["channel_post"],"pending_update_count":%d,"last_error_date":%d,"last_error_message":"Connection refused"}`,
			url, pending, time.Now().Add(-failed).Unix())
	}
	for _, tc := range []struct {
		name, address, info, want string
	}{
		{"polling", "", `{"url":""}`, ""},
		{"foreign webhook while polling", "", hook("https://other.example.test/hook/token", 0, 0), "other.example.test"},
		{"registered", address, hook(address, 0, time.Hour), ""},
		{"lost registration", address, `{"url":""}`, "не зарегистрирован"},
		{"foreign webhook", address, hook("https://other.example.test/hook/token", 0, 0), "other.example.test"},
		{"missing events", address, `{"url":"` + address + `","allowed_updates":["message"]}`, "нужные события"},
		{"deliveries fail", address, hook(address, 3, time.Minute), "Connection refused"},
		{"recovered, the queue is being delivered", address, hook(address, 3, time.Hour), ""},
		{"recovered", address, hook(address, 0, time.Minute), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) {
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, tc.info)
			})
			err := c.CheckIntake(t.Context(), tc.address, events, time.Now().Add(-10*time.Minute))
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "/hook/token") {
				t.Fatalf("webhook secret leaked: %v", err)
			}
		})
	}
}
