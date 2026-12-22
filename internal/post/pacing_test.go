package post

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error {
	b.closed = true

	return nil
}

func ok() *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}
}

// request sends one POST counted against the channel.
func request(ctx context.Context, transport http.RoundTripper, address, channel string) error {
	req, err := http.NewRequestWithContext(PaceFor(ctx, channel), http.MethodPost, address, strings.NewReader("body"))
	if err != nil {
		return err
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}

	return resp.Body.Close()
}

func TestPacingClosesRequestBodyWhenCanceledBeforeSending(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	body := &trackedBody{Reader: strings.NewReader("unsent body")}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test", body)
	if err != nil {
		t.Fatal(err)
	}
	transport := PacedTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("a canceled request reached the next transport")

		return nil, errors.New("unexpected send")
	}), time.Second)
	resp, err := transport.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("cancellation must be a known non-publication: %v", err)
	}
	if !body.closed {
		t.Fatal("the unsent request body was not closed")
	}
}

func TestPacingSharesDestinationAcrossWorkersAndRespectsGlobalBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		byChannel := map[string][]time.Time{}
		var all []time.Time
		transport := PacedTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			key, _ := req.Context().Value(channelPacingKey{}).(string)
			mu.Lock()
			defer mu.Unlock()
			now := time.Now()
			all = append(all, now)
			byChannel[key] = append(byChannel[key], now)

			return ok(), nil
		}), 500*time.Millisecond)
		var wg sync.WaitGroup
		for i := range 80 {
			wg.Go(func() {
				channel := strconv.Itoa(i + 100)
				if i < 5 {
					channel = "-42"
				}
				if err := request(t.Context(), transport, "https://example.test", channel); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		slices.SortFunc(all, time.Time.Compare)
		if len(all) != 80 {
			t.Fatalf("requests=%d", len(all))
		}
		for i := 1; i < len(all); i++ {
			if gap := all[i].Sub(all[i-1]); gap < 33*time.Millisecond {
				t.Fatalf("global gap=%s", gap)
			}
		}
		for key, times := range byChannel {
			for i := 1; i < len(times); i++ {
				if gap := times[i].Sub(times[i-1]); gap < 500*time.Millisecond {
					t.Fatalf("channel %s gap=%s", key, gap)
				}
			}
		}
	})
}

func TestPacingCancellationDoesNotSendOrReserveASlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		transport := PacedTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++

			return ok(), nil
		}), time.Second)
		if err := request(t.Context(), transport, "https://example.test", "42"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- request(ctx, transport, "https://example.test", "42") }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, ErrRejected) {
			t.Fatalf("wait cancellation must be a known non-publication: %v", err)
		}
		if calls != 1 {
			t.Fatalf("sent after cancellation, calls=%d", calls)
		}
		// A cancelled waiter must not reserve the channel's next slot.
		before := time.Now()
		if err := request(t.Context(), transport, "https://example.test", "42"); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(before); elapsed != time.Second {
			t.Fatalf("cancellation consumed a future slot: %s", elapsed)
		}
	})
}

// forgotten is a connection a firewall has dropped without telling anybody:
// what is written into it disappears.
type forgotten struct {
	net.Conn
	dropped *atomic.Bool
}

func (c forgotten) Write(p []byte) (int, error) {
	if c.dropped.Load() {
		return len(p), nil
	}

	return c.Conn.Write(p)
}

func TestTransportReplacesADeadConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.EnableHTTP2 = true
		memory := server.Client().Transport.(*http.Transport)
		opened := make(chan *atomic.Bool, 3)
		transport := Transport()
		transport.TLSClientConfig = memory.TLSClientConfig.Clone()
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := memory.DialTLSContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			dropped := new(atomic.Bool)
			opened <- dropped

			return forgotten{conn.(*tls.Conn).NetConn(), dropped}, nil
		}
		defer transport.CloseIdleConnections()
		// ask tells how long a request took.
		ask := func() (time.Duration, error) {
			start := time.Now()
			err := request(t.Context(), transport, "https://example.com", "")

			return time.Since(start), err
		}
		if _, err := ask(); err != nil {
			t.Fatal(err)
		}
		(<-opened).Store(true)
		if took, err := ask(); err == nil || took > time.Minute {
			t.Fatalf("the request lost in the connection returned after %s: %v", took, err)
		}
		if took, err := ask(); err != nil || took != 0 {
			t.Fatalf("no new connection: %s, %v", took, err)
		}
		(<-opened).Store(true)
		time.Sleep(time.Minute)
		if took, err := ask(); err != nil || took != 0 {
			t.Fatalf("the dead connection was not noticed while idle: %s, %v", took, err)
		}
	})
}

// A platform that does not answer at all certainly published nothing, but once
// a request has a connection its loss leaves the outcome unknown.
func TestOnlyARequestWithoutAConnectionIsUnsent(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + listener.Addr().String()
	_ = listener.Close()
	dropping := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		panic(http.ErrAbortHandler) // the request is received, the response is lost
	}))
	defer dropping.Close()

	transport := PacedTransport(&http.Transport{DisableKeepAlives: true}, 0)
	if err := request(t.Context(), transport, refused, "1"); !Temporary(err) || !errors.Is(err, ErrRejected) {
		t.Fatalf("a refused connection must be repeatable: %v", err)
	}
	if err := request(t.Context(), transport, dropping.URL, "1"); err == nil || errors.Is(err, ErrRejected) {
		t.Fatalf("a lost response must stay unknown: %v", err)
	}
}
