package post

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

var (
	// ErrRejected means the platform certainly did not publish the message.
	ErrRejected = errors.New("платформа отклонила публикацию")
	// ErrCopyMissing means the copy to edit was removed on the target platform.
	ErrCopyMissing = errors.New("копия сообщения отсутствует")
	// ErrNotChannel means the settings name a group or a person: a mistake to
	// fix before anything is published there.
	ErrNotChannel = errors.New("это не канал")
)

const (
	// PublishAttempts limits quick retries of confirmed rejections such as 429.
	PublishAttempts = 5
	// ProcessingWait is how long to wait for MAX to process an uploaded
	// attachment: transcoding a video can take minutes.
	ProcessingWait = 10 * time.Minute
	// longestPause is the longest wait between two attempts in place. A platform
	// that asks for more gets it in the queue, where the other channels go on.
	longestPause = 30 * time.Second
	// unsentPause is the first pause after a request that never left.
	unsentPause = 2 * time.Second
)

// Rejection is a request that certainly had no effect. Every other error of a
// publication leaves its outcome unknown.
type Rejection struct {
	Message string
	Delay   time.Duration // positive when the same request may succeed later
	// Processing marks an attachment the platform has not processed yet.
	// Such retries are limited by ProcessingWait instead of PublishAttempts.
	Processing bool
	Cause      error
}

func (e *Rejection) Error() string { return e.Message }

func (e *Rejection) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrRejected}
	}

	return []error{ErrRejected, e.Cause}
}

// Unsent is a request that did not reach the platform: the host is down or the
// wait for the rate limiter was cancelled. Repeating it cannot create a duplicate.
func Unsent(err error) *Rejection {
	return &Rejection{Message: err.Error(), Delay: unsentPause, Cause: err}
}

// Temporary reports a rejection caused by the state of the platform and not by
// the message: the post has to wait in the queue.
func Temporary(err error) bool {
	rejection, ok := errors.AsType[*Rejection](err)

	return ok && rejection.Delay > 0 && !rejection.Processing
}

// Delay is how long to wait before the same request, 0 when nobody has told.
func Delay(err error) time.Duration {
	if rejection, ok := errors.AsType[*Rejection](err); ok {
		return rejection.Delay
	}

	return 0
}

type finalError struct{ error }

func (e finalError) Unwrap() error { return e.error }

// Final marks an error that another attempt will not fix.
func Final(err error) error { return finalError{err} }

func IsFinal(err error) bool {
	if rejection, ok := errors.AsType[*Rejection](err); ok {
		return rejection.Delay == 0
	}
	_, ok := errors.AsType[finalError](err)

	return ok
}

// RateLimitDelay reads Retry-After.
func RateLimitDelay(header string) time.Duration {
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(min(seconds, 600)) * time.Second
	}

	return 2 * time.Second
}

// Refused reports a status that proves the request had no effect. After a 408
// or 5xx the message may have been published.
func Refused(status int) bool {
	return status >= http.StatusBadRequest && status < http.StatusInternalServerError && status != http.StatusRequestTimeout
}

// RetryPublish repeats only explicit rejections. A lost response or a 5xx
// might follow a successful publication and must go to the delivery journal.
// Pauses grow 2, 4, 8, 16 seconds; an attachment still being processed is
// checked every 30 seconds after that until ProcessingWait runs out.
func RetryPublish(ctx context.Context, fn func() ([]string, error)) ([]string, error) {
	deadline := time.Now().Add(ProcessingWait)
	rejected := 0
	for attempt := 1; ; attempt++ {
		ids, err := fn()
		known, ok := errors.AsType[*Rejection](err)
		if !ok || known.Delay <= 0 || known.Delay > longestPause {
			return ids, err
		}
		pause := min(max(known.Delay, time.Duration(1<<min(attempt, 5))*time.Second), longestPause)
		if known.Processing {
			if time.Now().Add(pause).After(deadline) {
				return ids, err
			}
		} else if rejected++; rejected == PublishAttempts {
			return ids, err
		}
		slog.Warn("повтор публикации", "attempt", attempt, "pause", pause, "err", err)
		if !sleep(ctx, pause) {
			return ids, err
		}
	}
}

// Retry repeats a request that is safe to repeat until it succeeds, fails for
// good, or runs out of attempts: 2, 4, 8, 16 seconds apart, or as far as the
// platform asks.
func Retry(ctx context.Context, fn func() error) error {
	const attempts = 5
	pause := 2 * time.Second
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || attempt == attempts || IsFinal(err) || Delay(err) > longestPause {
			return err
		}
		slog.Warn("повтор после ошибки", "attempt", attempt, "err", err)
		if !sleep(ctx, max(pause, Delay(err))) {
			return err
		}
		pause *= 2
	}
}

func sleep(ctx context.Context, pause time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(pause):
		return true
	}
}

// WithoutURL strips the request URL from an error: it may hold a token or secret.
func WithoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}

	return err
}

// WithoutPath strips the file path from an error: a local Bot API server's
// paths contain the bot token.
func WithoutPath(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("%s: %w", pathErr.Op, pathErr.Err)
	}

	return err
}
