package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

var channel = post.Channel{Key: post.Key{Platform: post.Telegram, ID: -100}, Title: "Канал"}

// testClient works with a fake Bot API: handler gets the method and the request.
func testClient(t *testing.T, handler func(w http.ResponseWriter, method string, req *http.Request)) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		method := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
		if method == "getMe" {
			fmt.Fprint(w, `{"ok":true,"result":{"id":123,"is_bot":true,"first_name":"bot"}}`)

			return
		}
		handler(w, method, req)
	}))
	t.Cleanup(server.Close)
	c, err := New("123:secret", Options{LocalURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func refuse(w http.ResponseWriter, code int, description string) {
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":%q}`, code, description)
}

func TestSendTellsRejectionsFromUnknownOutcomes(t *testing.T) {
	// contradiction is an answer whose status and code do not agree: nothing in
	// it proves that the message was not published unless both say so.
	contradiction := func(status, code int) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":"reason"}`, code)
		}
	}
	for _, tc := range []struct {
		name                string
		answer              func(w http.ResponseWriter)
		rejected, temporary bool
	}{
		{"bad request", func(w http.ResponseWriter) { refuse(w, http.StatusBadRequest, "Bad Request: text is too long") }, true, false},
		{"revoked token", func(w http.ResponseWriter) { refuse(w, http.StatusUnauthorized, "Unauthorized") }, true, false},
		{"server error", func(w http.ResponseWriter) { refuse(w, http.StatusBadGateway, "Bad Gateway") }, false, false},
		{"refused by a proxy", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			fmt.Fprint(w, "<html>")
		}, true, false},
		{"server error of a proxy", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, "<html>")
		}, false, false},
		{"refusal with a good status", contradiction(http.StatusOK, 400), true, false},
		{"server error with a good status", contradiction(http.StatusOK, 500), false, false},
		{"refusal in a server error", contradiction(http.StatusInternalServerError, 400), false, false},
		{"rate limit in a server error", contradiction(http.StatusInternalServerError, 429), false, false},
		{"page instead of an answer", func(w http.ResponseWriter) { fmt.Fprint(w, "<html>") }, false, false},
		{"lost response", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, false, false},
		{"no message id", func(w http.ResponseWriter) { fmt.Fprint(w, `{"ok":true,"result":{}}`) }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) { tc.answer(w) })
			_, err := c.Send(t.Context(), channel.Key, post.Message{Text: "post"})
			if err == nil || errors.Is(err, post.ErrRejected) != tc.rejected || post.Temporary(err) != tc.temporary {
				t.Fatalf("rejected=%t temporary=%t: %v", errors.Is(err, post.ErrRejected), post.Temporary(err), err)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("the token leaked: %v", err)
			}
		})
	}
}

func TestPublicationsUseDestinationPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()

			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		})
		c := &Client{baseURL: "https://telegram.test", token: "token", http: &http.Client{Transport: post.PacedTransport(transport, 3*time.Second)}}
		for range 3 {
			if _, err := c.Send(t.Context(), channel.Key, post.Message{Text: "post"}); err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(start); elapsed != 6*time.Second {
			t.Fatalf("messages to one channel were not paced: %s", elapsed)
		}
	})
}

func TestRateLimitTellsWhenToTryAgain(t *testing.T) {
	for name, limit := range map[string]func(w http.ResponseWriter){
		"by Telegram": func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":17}}`)
		},
		"by a proxy": func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
		},
	} {
		c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) { limit(w) })
		err := c.call(t.Context(), "sendMessage", map[string]any{"chat_id": -100}, nil, nil)
		if !post.Temporary(err) || post.Delay(err) != 17*time.Second {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) {
		fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":17}}`)
	})
	if err := c.Check(t.Context(), channel); post.IsFinal(err) || post.Delay(err) != 17*time.Second {
		t.Errorf("rights: %v", err)
	}
}

// A token can be copied with an extra character: Telegram gets it as it is,
// and the address of the request must not get into the log or to the admin.
func TestNewHidesTheToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	t.Cleanup(server.Close)
	for _, token := range []string{"123:secret", "123:secret\u200b", "123:sec\nret", `"123:secret"`, "123: secret", "123:secret%"} {
		_, err := New(token, Options{LocalURL: server.URL})
		if err == nil || strings.Contains(err.Error(), "sec") {
			t.Errorf("%q: %v", token, err)
		}
	}
}

func TestNotifyStopsWithItsContext(t *testing.T) {
	started := make(chan struct{})
	c := testClient(t, func(_ http.ResponseWriter, _ string, req *http.Request) {
		_ = req.ParseMultipartForm(1 << 20)
		close(started)
		<-req.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Notify(ctx, 777, "test") }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the message outlived its context")
	}
}

func TestResolve(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ string, req *http.Request) {
		switch req.FormValue("chat_id") {
		case "@news", "-100":
			fmt.Fprint(w, `{"ok":true,"result":{"id":-100,"type":"channel","title":"News","username":"news"}}`)
		case "@group":
			fmt.Fprint(w, `{"ok":true,"result":{"id":-200,"type":"supergroup","title":"Group"}}`)
		case "@limited":
			refuse(w, http.StatusTooManyRequests, "Too Many Requests")
		default:
			refuse(w, http.StatusBadRequest, "Bad Request: chat not found")
		}
	})
	for _, ref := range []string{"https://t.me/news", "@news", "-100"} {
		got, err := c.Resolve(t.Context(), ref)
		if err != nil || got != (post.Channel{Key: post.Key{Platform: post.Telegram, ID: -100}, Title: "News"}) {
			t.Fatalf("%s: %+v, %v", ref, got, err)
		}
	}
	for _, tc := range []struct {
		ref               string
		final, notChannel bool
	}{
		{"@missing", true, false},
		{"@group", false, true},    // a mistake in the settings
		{"@limited", false, false}, // Telegram will answer later
	} {
		_, err := c.Resolve(t.Context(), tc.ref)
		if err == nil || post.IsFinal(err) != tc.final || errors.Is(err, post.ErrNotChannel) != tc.notChannel {
			t.Fatalf("%s: final=%t, %v", tc.ref, post.IsFinal(err), err)
		}
		if strings.Contains(err.Error(), "не найден") != tc.final {
			t.Errorf("%s: misleading %v", tc.ref, err)
		}
	}
}

func TestChannelRights(t *testing.T) {
	for _, tc := range []struct {
		name, member     string
		reads, publishes bool
	}{
		{"removed", `{"status":"left"}`, false, false},
		{"reader", `{"status":"administrator"}`, true, false},
		{"publisher", `{"status":"administrator","can_post_messages":true}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ string, req *http.Request) {
				if user := req.FormValue("user_id"); user != "123" {
					t.Errorf("rights of user %q", user)
				}
				fmt.Fprintf(w, `{"ok":true,"result":%s}`, tc.member)
			})
			if err := c.CheckSource(t.Context(), channel); (err == nil) != tc.reads || err != nil && !post.IsFinal(err) {
				t.Errorf("reads: %v", err)
			}
			if err := c.Check(t.Context(), channel); (err == nil) != tc.publishes || err != nil && !post.IsFinal(err) {
				t.Errorf("publishes: %v", err)
			}
		})
	}
}
