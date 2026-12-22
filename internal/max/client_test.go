package max

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/smotim/perepost/certs"
	"github.com/smotim/perepost/internal/post"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

var channel = post.Channel{Key: post.Key{Platform: post.MAX, ID: -42}, Title: "Канал MAX"}

// testClient works with a fake MAX API.
func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New("token", Options{BaseURL: server.URL, MediaDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func refuse(w http.ResponseWriter, status int, code, message string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"code":%q,"message":%q}`, code, message)
}

func TestRefusalsTellWhenToAskAgain(t *testing.T) {
	const reason = `{"code":"chat.denied","message":"Access denied"}`
	for _, tc := range []struct {
		status     int
		retryAfter string
		body       string
		final      bool
		delay      time.Duration
		want       string
	}{
		{http.StatusBadRequest, "", reason, true, 0, "MAX ответил 400 Bad Request: chat.denied: Access denied"},
		{http.StatusForbidden, "", reason, true, 0, "MAX ответил 403 Forbidden: chat.denied: Access denied"},
		{http.StatusNotFound, "", "<html>", true, 0, "MAX ответил 404 Not Found"},
		{http.StatusUnauthorized, "", reason, false, time.Minute, "MAX ответил 401 Unauthorized: chat.denied: Access denied"},
		{http.StatusTooManyRequests, "17", "", false, 17 * time.Second, "MAX ответил 429 Too Many Requests"},
		{http.StatusRequestTimeout, "", "", false, 0, "MAX ответил 408 Request Timeout"},
		{http.StatusServiceUnavailable, "", reason, false, 0, "MAX ответил 503 Service Unavailable: chat.denied: Access denied"},
	} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", tc.retryAfter)
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		})
		err := c.Check(t.Context(), channel)
		if err == nil || post.IsFinal(err) != tc.final || post.Delay(err) != tc.delay || !strings.HasSuffix(err.Error(), "«Канал MAX»: "+tc.want) {
			t.Errorf("final=%t, delay %s: %v", post.IsFinal(err), post.Delay(err), err)
		}
	}
}

func TestPublicMediaDialReportsWhenNoPublicAddressExists(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "10.0.0.1:443", "100.64.0.1:443", "169.254.169.254:80", "[::1]:443", "[::ffff:192.168.0.1]:443"} {
		conn, err := dialPublic(t.Context(), "tcp", address)
		if conn != nil {
			_ = conn.Close()
			t.Fatalf("private address %s must not be dialed", address)
		}
		if err == nil || !strings.Contains(err.Error(), "нет публичного адреса") {
			t.Fatalf("%s: missing public-address diagnosis: %v", address, err)
		}
	}
}

func TestPublicMediaDialPreservesCancellationCause(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conn, err := dialPublic(ctx, "tcp", "1.1.1.1:443")
	if conn != nil {
		_ = conn.Close()
		t.Fatal("cancelled dial must not connect")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dial cancellation cause lost: %v", err)
	}
}

func TestEmbeddedRootVerifiesTheMaxChain(t *testing.T) {
	transport, err := trustingTransport()
	if err != nil {
		t.Fatal(err)
	}

	// The intermediate MAX sends with its certificate must chain up to the embedded root
	data, err := os.ReadFile("testdata/russian_trusted_sub_ca.pem")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	sub, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sub.Verify(x509.VerifyOptions{Roots: transport.TLSClientConfig.RootCAs}); err != nil {
		t.Fatalf("sub CA does not verify against the embedded root: %v", err)
	}

	// It joins the system roots instead of replacing them.
	want, err := x509.SystemCertPool()
	if err != nil {
		t.Fatal(err)
	}
	if want.AppendCertsFromPEM(certs.RussianRoot); !transport.TLSClientConfig.RootCAs.Equal(want) {
		t.Error("the system roots are lost")
	}

	// Attachments can live on any host, but only Russian ones may use that root.
	media, ok := mediaClient(transport).Transport.(byDomain)
	if !ok {
		t.Fatal("the media client does not tell domains apart")
	}
	if russian := media.russian.(*http.Transport); russian.TLSClientConfig.RootCAs != transport.TLSClientConfig.RootCAs || russian.Proxy != nil {
		t.Error("russian domains need the embedded root")
	}
	if other := media.other.(*http.Transport); other.TLSClientConfig.RootCAs != nil || other.Proxy != nil {
		t.Error("other domains must be checked against the system roots alone")
	}
}

func TestOnlyRussianDomainsMayUseTheRussianRoot(t *testing.T) {
	var used string
	through := func(name string) http.RoundTripper {
		return roundTripFunc(func(*http.Request) (*http.Response, error) {
			used = name

			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
	}
	media := &http.Client{Transport: byDomain{russian: through("russian"), other: through("other")}}
	for host, want := range map[string]string{
		"i.oneme.ru": "russian", "i.oneme.ru:443": "russian", "VK.RU.": "russian", "example.su": "russian", "xn--80adxhks.xn--p1ai": "russian",
		"example.com": "other", "ru": "other", "example.ru.com": "other", "max.ru.evil.org": "other", "1.2.3.4": "other",
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+host+"/a.ru", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := media.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if used != want {
			t.Errorf("%s went through the %s roots", host, used)
		}
	}
}

func TestMediaRedirectsStayOnHTTPS(t *testing.T) {
	transport, err := trustingTransport()
	if err != nil {
		t.Fatal(err)
	}
	redirect := mediaClient(transport).CheckRedirect
	for _, tc := range []struct {
		address string
		hops    int
		follow  bool
	}{
		{"https://cdn.example.ru/a", 1, true},
		{"http://cdn.example.ru/a", 1, false},
		{"https://user:password@cdn.example.ru/a", 1, false},
		{"https://cdn.example.ru/a", 5, false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := redirect(req, make([]*http.Request, tc.hops)); (err == nil) != tc.follow {
			t.Errorf("%s after %d hops: %v", tc.address, tc.hops, err)
		}
	}
}

func TestNewRemovesDownloadsOfAnInterruptedProcess(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"download-1", "download-2", "keep"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := New("token", Options{MediaDir: dir}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "keep" {
		t.Fatalf("left %v, %v", entries, err)
	}
}

func TestChannelRights(t *testing.T) {
	for _, tc := range []struct {
		name, membership string
		reads, publishes bool
	}{
		{"member", `{"permissions":["write","read_all_messages"]}`, false, false},
		{"reader", `{"is_admin":true,"permissions":["read_all_messages"]}`, true, false},
		{"writer", `{"is_admin":true,"permissions":["write"]}`, false, true},
		{"legacy writer", `{"is_admin":true,"permissions":["post_edit_delete_message"]}`, false, true},
		{"owner", `{"is_owner":true}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/chats/-42/members/me" {
					t.Errorf("unexpected %s", req.URL.Path)
				}
				fmt.Fprint(w, tc.membership)
			})
			if err := c.Check(t.Context(), channel); (err == nil) != tc.publishes || err != nil && !post.IsFinal(err) {
				t.Errorf("publishes: %v", err)
			}
			if err := c.CheckSource(t.Context(), channel); (err == nil) != tc.reads || err != nil && !post.IsFinal(err) {
				t.Errorf("reads: %v", err)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/chats/-42", "/chats/news":
			fmt.Fprint(w, `{"chat_id":-42,"type":"channel","title":"News"}`)
		case "/chats/-7":
			fmt.Fprint(w, `{"chat_id":-7,"type":"chat","title":"Group"}`)
		case "/chats/-8", "/chats/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/chats/-9", "/chats/revoked":
			refuse(w, http.StatusUnauthorized, "verify.token", "Invalid access_token")
		default:
			refuse(w, http.StatusNotFound, "chat.not.found", "Chat not found")
		}
	})
	for _, ref := range []string{"-42", "https://max.ru/news", "news"} {
		if got, err := c.Resolve(t.Context(), ref); err != nil || got.ID != -42 || got.Platform != post.MAX || got.Title != "News" {
			t.Fatalf("%s: %+v, %v", ref, got, err)
		}
	}
	for _, tc := range []struct {
		ref               string
		final, notChannel bool
		hint              string
	}{
		{"-1", true, false, "проверьте, что бот — администратор"},
		{"42", true, false, "попробуйте -42"},
		{"missing", true, false, "web.max.ru"},
		{"-7", false, true, "Group"},
		// Neither says anything about the channel: the platform is down or the token is revoked.
		{"-8", false, false, "503"},
		{"busy", false, false, "503"},
		{"-9", false, false, "verify.token"},
		{"revoked", false, false, "verify.token"},
	} {
		_, err := c.Resolve(t.Context(), tc.ref)
		if err == nil || post.IsFinal(err) != tc.final || errors.Is(err, post.ErrNotChannel) != tc.notChannel || !strings.Contains(err.Error(), tc.hint) {
			t.Errorf("%s: final=%t, %v", tc.ref, post.IsFinal(err), err)
		}
		if err != nil && strings.Contains(err.Error(), "не найден") != tc.final {
			t.Errorf("%s: misleading %v", tc.ref, err)
		}
	}
}
