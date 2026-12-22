package post

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// call sends an update with the secret and returns the status of the answer.
func call(ctx context.Context, hook http.Handler, secret string, update io.Reader) int {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/webhook", update)
	req.Header.Set("X-Secret", secret)
	res := httptest.NewRecorder()
	hook.ServeHTTP(res, req)

	return res.Code
}

func TestWebhookTellsAboutAnUpdateItCouldNotSave(t *testing.T) {
	hungUp, cancel := context.WithCancel(t.Context())
	cancel()
	full := errors.New("database or disk is full")
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		err    error
		status int
		told   bool
	}{
		{"saved", t.Context(), nil, http.StatusOK, false},
		{"not an update", t.Context(), ErrInvalidUpdate, http.StatusBadRequest, false},
		{"full disk", t.Context(), full, http.StatusServiceUnavailable, true},
		{"the platform has hung up", hungUp, context.Canceled, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var told error
			hook := ReceiveWebhook("X-Secret", "secret", func(context.Context, []byte) error { return tc.err }, func(err error) { told = err })
			if status := call(tc.ctx, hook, "secret", strings.NewReader("update")); status != tc.status || (told != nil) != tc.told {
				t.Fatalf("status %d, told %v", status, told)
			}
		})
	}
}

func TestWebhookAcceptsOnlyAWholeUpdate(t *testing.T) {
	const limit = 2 << 20
	accepted := 0
	hook := ReceiveWebhook("X-Secret", "secret", func(_ context.Context, payload []byte) error {
		accepted += len(payload)

		return nil
	}, nil)
	for _, tc := range []struct {
		update io.Reader
		status int
	}{
		{strings.NewReader(strings.Repeat("x", limit)), http.StatusOK},
		{strings.NewReader(strings.Repeat("x", limit+1)), http.StatusRequestEntityTooLarge},
		{iotest.ErrReader(io.ErrUnexpectedEOF), http.StatusBadRequest},
	} {
		if status := call(t.Context(), hook, "secret", tc.update); status != tc.status {
			t.Errorf("status %d, want %d", status, tc.status)
		}
	}
	if accepted != limit {
		t.Errorf("accepted %d bytes", accepted)
	}
}

func TestWrongWebhookSecretIsLoggedOnceAnHour(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	synctest.Test(t, func(t *testing.T) {
		hook := ReceiveWebhook("X-Secret", "secret", func(context.Context, []byte) error { return nil }, nil)
		for hour := 1; hour <= 2; hour++ {
			for range 3 {
				if status := call(t.Context(), hook, "guess", strings.NewReader("update")); status != http.StatusUnauthorized {
					t.Fatalf("status %d", status)
				}
			}
			if lines := strings.Count(log.String(), "/webhook"); lines != hour || strings.Contains(log.String(), "guess") {
				t.Fatalf("hour %d: %s", hour, log.String())
			}
			time.Sleep(time.Hour)
		}
	})
}
