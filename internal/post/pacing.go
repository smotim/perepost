package post

import (
	"context"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// Transport is the standard one that also notices dead connections. A NAT or a
// firewall can drop an idle HTTP/2 connection without a word, and every request
// sent into it would wait for its timeout.
func Transport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second}

	return transport
}

type channelPacingKey struct{}

// PaceFor names the channel a request is counted against.
// The destination is request metadata, also for edits addressed by message ID.
func PaceFor(ctx context.Context, channel string) context.Context {
	return context.WithValue(ctx, channelPacingKey{}, channel)
}

type rateTransport struct {
	next     http.RoundTripper
	global   *rate.Limiter
	interval time.Duration
	mu       sync.Mutex
	channels map[string]*rate.Limiter
}

func (t *rateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	channel, _ := req.Context().Value(channelPacingKey{}).(string)
	if err := t.wait(req.Context(), channel); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, Unsent(err)
	}
	// Without a connection nothing reached the platform, whatever the error is.
	// Once there is one, a failed request may still have been carried out.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	resp, err := t.next.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil && !connected.Load() {
		return nil, Unsent(err)
	}

	return resp, err
}

// Acquire both budgets together, immediately before sending. Waiting for two
// independent reservations in sequence could bunch a channel's requests after
// a busy global queue. Cancel tentative reservations before waiting instead.
func (t *rateTransport) wait(ctx context.Context, key string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		t.mu.Lock()
		now := time.Now()
		global := t.global.ReserveN(now, 1)
		delay := global.DelayFrom(now)
		var channel *rate.Reservation
		if key != "" {
			limiter := t.channels[key]
			if limiter == nil {
				limiter = rate.NewLimiter(rate.Every(t.interval), 1)
				t.channels[key] = limiter
			}
			channel = limiter.ReserveN(now, 1)
			delay = max(delay, channel.DelayFrom(now))
		}
		if delay == 0 {
			t.mu.Unlock()
			return nil
		}
		global.CancelAt(now)
		if channel != nil {
			channel.CancelAt(now)
		}
		t.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// PacedTransport limits requests to 30 a second overall and to one per interval
// for a channel named by PaceFor. Requests that never got a connection come
// back as Unsent.
func PacedTransport(next http.RoundTripper, interval time.Duration) http.RoundTripper {
	return &rateTransport{next: next, global: rate.NewLimiter(30, 1), interval: interval, channels: make(map[string]*rate.Limiter)}
}
