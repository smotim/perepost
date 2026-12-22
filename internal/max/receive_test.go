package max

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

var destination = []post.Key{{Platform: post.Telegram, ID: -100}}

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
	p, err := db.Next(t.Context(), source, time.Now(), destination, destination)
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

func testWebhook(t *testing.T, db *store.Store, sources map[int64]post.Sync) http.Handler {
	t.Helper()

	return Webhook("secret", db, sources, func(err error) { t.Errorf("not saved: %v", err) })
}

func submit(t *testing.T, hook http.Handler, secret, body string, want int) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-Max-Bot-Api-Secret", secret)
	res := httptest.NewRecorder()
	hook.ServeHTTP(res, req)
	if res.Code != want {
		t.Fatalf("webhook status %d, want %d", res.Code, want)
	}
}

func TestWebhookReadsOnlyRoutingFields(t *testing.T) {
	for _, tc := range []struct {
		name, recipient, body, mid string
	}{
		{"body ID takes precedence", `"post_id":123`, `"mid":"mid.1","text":"post"`, "mid.1"},
		{"numeric fallback keeps precision", `"post_id":9007199254740993`, `"text":"post"`, "9007199254740993"},
		{"string fallback", `"post_id":"mid.fallback"`, `"text":"post"`, "mid.fallback"},
		{"irrelevant recipient field", `"user_id":"not-an-integer"`, `"mid":"mid.2","text":"post"`, "mid.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testStore(t)
			hook := testWebhook(t, db, map[int64]post.Sync{channel.ID: {}})
			payload := fmt.Sprintf(`{"update_type":"message_created","message":{"recipient":{"chat_id":-42,"chat_type":"channel",%s},"body":{%s}}}`, tc.recipient, tc.body)
			submit(t, hook, "wrong", payload, http.StatusUnauthorized)
			for range 2 {
				submit(t, hook, "secret", payload, http.StatusOK)
			}
			if p := take(t, db, channel.Key); p.Key != "message:"+tc.mid || len(p.Payloads) != 1 {
				t.Fatalf("post not persisted: %+v", p)
			}
			if p := take(t, db, channel.Key); p.Found() {
				t.Fatalf("post persisted twice: %+v", p)
			}
		})
	}
}

func TestWebhookQueuesOnlyTheChangesTheRoutesNeed(t *testing.T) {
	const (
		message = `{"update_type":%q,"timestamp":10,"message":{"recipient":{"chat_type":%q,"chat_id":%d},"body":{"mid":"mid.1","text":"text"}}}`
		removal = `{"update_type":"message_removed","timestamp":11,"chat_id":%d,"message_id":"mid.1"}`
	)
	db := testStore(t)
	plain := post.Key{Platform: post.MAX, ID: -43}
	hook := testWebhook(t, db, map[int64]post.Sync{channel.ID: {Edits: true, Deletes: true}, plain.ID: {}})
	for _, id := range []int64{channel.ID, plain.ID, -999} {
		submit(t, hook, "secret", fmt.Sprintf(message, "message_edited", "channel", id), http.StatusOK)
		submit(t, hook, "secret", fmt.Sprintf(removal, id), http.StatusOK)
	}
	submit(t, hook, "secret", fmt.Sprintf(message, "message_created", "chat", plain.ID), http.StatusOK) // not a channel
	submit(t, hook, "secret", `{"update_type":"bot_started"}`, http.StatusOK)
	// Nothing to recognize a repetition or a later change by.
	submit(t, hook, "secret", `{"update_type":"message_created","message":{"recipient":{"chat_type":"channel","chat_id":-43},"body":{"text":"text"}}}`, http.StatusOK)

	for _, want := range []struct {
		kind string
		at   int64
	}{{"message_edited", 10}, {store.ChangeRemoved, 11}} {
		p := take(t, db, channel.Key)
		var event store.Change
		if !p.IsChange() || json.Unmarshal(p.Payloads[0], &event) != nil || event.Kind != want.kind || event.At != want.at || event.Root() != "message:mid.1" {
			t.Fatalf("want %s, got %+v", want.kind, event)
		}
	}
	for _, source := range []post.Key{channel.Key, plain, {Platform: post.MAX, ID: -999}} {
		if p := take(t, db, source); p.Found() {
			t.Fatalf("unexpected in the queue of %s: %+v", source, p)
		}
	}
}

func TestWebhookLogsMalformedEventWithoutPayload(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	db := testStore(t)
	hook := testWebhook(t, db, map[int64]post.Sync{channel.ID: {}})
	for _, tc := range []struct {
		name, payload string
	}{
		{"envelope", `{"update_type":"message_created","timestamp":"invalid","message":{"body":{"text":"private-post-contents"}}}`},
		{"routing fields", `{"update_type":"message_created","message":{"recipient":{"chat_id":"invalid","chat_type":"channel"},"body":{"mid":"mid.1","text":"private-post-contents"}}}`},
		{"fallback ID", `{"update_type":"message_created","message":{"recipient":{"chat_id":-42,"chat_type":"channel","post_id":true},"body":{"text":"private-post-contents"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			submit(t, hook, "secret", tc.payload, http.StatusBadRequest)
			log := output.String()
			if !strings.Contains(log, "message_created") || !strings.Contains(log, "cannot unmarshal") {
				t.Fatalf("missing event type or decode error: %q", log)
			}
			if strings.Contains(log, "private-post-contents") || strings.Contains(log, tc.payload) {
				t.Fatalf("payload leaked: %q", log)
			}
		})
	}
	if p := take(t, db, channel.Key); p.Found() {
		t.Fatalf("invalid posts must not be queued: %+v", p)
	}
}

// MAX drops a subscription after eight hours without a successful answer, so
// the health check has to notice and subscribe again.
func TestRegister(t *testing.T) {
	const address = "https://our.example.test/max"
	type subscription struct {
		URL         string   `json:"url"`
		Secret      string   `json:"secret,omitempty"`
		UpdateTypes []string `json:"update_types"`
		Version     string   `json:"version"`
	}
	events := Events(post.Sync{Edits: true})
	for _, tc := range []struct {
		name     string
		existing []subscription
		renew    bool
		want     []string // events subscribed to; nil: no request
		fails    bool
	}{
		{"subscribed", []subscription{{URL: address, UpdateTypes: []string{"message_edited", "message_created", "bot_started"}}}, false, nil, false},
		{"dropped", nil, false, events, false},
		{"other events", []subscription{{URL: address, Version: "1.2", UpdateTypes: []string{"bot_started", "message_created"}}}, false,
			[]string{"message_created", "message_edited", "bot_started"}, false},
		{"another secret", []subscription{{URL: address, UpdateTypes: events}}, true, events, false},
		{"another service", []subscription{{URL: "https://other.example.test/hook/token"}}, true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []subscription
			c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/subscriptions" {
					t.Errorf("unexpected %s", req.URL.Path)
				}
				if req.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(map[string]any{"subscriptions": tc.existing})

					return
				}
				var s subscription
				if err := json.NewDecoder(req.Body).Decode(&s); err != nil || req.Method != http.MethodPost {
					t.Errorf("%s: %v", req.Method, err)
				}
				requests = append(requests, s)
				fmt.Fprint(w, `{"success":true}`)
			})
			existed, err := c.Register(t.Context(), address, "secret", events, tc.renew)
			if (err != nil) != tc.fails || existed != (!tc.fails && tc.existing != nil) {
				t.Fatalf("existed=%t, %v", existed, err)
			}
			if err != nil && strings.Contains(err.Error(), "token") {
				t.Fatalf("a foreign address leaked: %v", err)
			}
			if tc.want == nil {
				if len(requests) != 0 {
					t.Fatalf("unexpected requests %+v", requests)
				}

				return
			}
			if len(requests) != 1 || requests[0].URL != address || requests[0].Secret != "secret" || !slices.Equal(requests[0].UpdateTypes, tc.want) {
				t.Fatalf("requests %+v", requests)
			}
			if tc.existing != nil && requests[0].Version != tc.existing[0].Version {
				t.Fatalf("version changed: %+v", requests[0])
			}
		})
	}
}
