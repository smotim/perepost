package post

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// ErrInvalidUpdate means the platform should not send this update again.
var ErrInvalidUpdate = errors.New("некорректное событие вебхука")

// ReceiveWebhook checks the secret and hands the body to accept. The platform
// gets 200 only once the update is saved. broken is told about an update that
// could not be: the platform repeats it, but not forever.
func ReceiveWebhook(header, secret string, accept func(context.Context, []byte) error, broken func(error)) http.Handler {
	refused := rate.Sometimes{First: 1, Interval: time.Hour} // strangers come here too

	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}
		if subtle.ConstantTimeCompare([]byte(req.Header.Get(header)), []byte(secret)) != 1 {
			refused.Do(func() {
				slog.Warn("вебхук отклонён, секрет не совпадает", "path", req.URL.Path)
			})
			w.WriteHeader(http.StatusUnauthorized)

			return
		}
		payload, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 2<<20))
		if err != nil {
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
			} else {
				w.WriteHeader(http.StatusBadRequest)
			}

			return
		}
		if err := accept(req.Context(), payload); err != nil {
			if errors.Is(err, ErrInvalidUpdate) {
				w.WriteHeader(http.StatusBadRequest)

				return
			}
			slog.Error("не удалось записать событие", "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			if req.Context().Err() == nil { // otherwise the platform has just hung up
				broken(err)
			}

			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

// HasEvents reports that a subscription covers every required event.
func HasEvents(current, required []string) bool {
	return !slices.ContainsFunc(required, func(event string) bool { return !slices.Contains(current, event) })
}

// ChannelName extracts a channel name from a link (https://t.me/name,
// t.me/name) or from @name.
func ChannelName(ref, host string) string {
	name := strings.TrimSpace(ref)
	name = strings.TrimPrefix(strings.TrimPrefix(name, "https://"), "http://")
	name = strings.TrimPrefix(strings.TrimPrefix(name, "www."), host+"/")
	name = strings.TrimSuffix(name, "/")

	return strings.TrimPrefix(name, "@")
}
