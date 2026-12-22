package post

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestPublishDoesNotRetryAnUnknownOutcome(t *testing.T) {
	unknown := errors.New("response lost")
	attempts := 0
	_, err := RetryPublish(t.Context(), func() ([]string, error) {
		attempts++

		return nil, unknown
	})
	if !errors.Is(err, unknown) || attempts != 1 {
		t.Fatalf("attempts=%d, err=%v", attempts, err)
	}
}

func TestPublishStopsRateLimitRetriesAfterFiveAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		_, err := RetryPublish(t.Context(), func() ([]string, error) {
			attempts++

			return nil, &Rejection{Message: "429", Delay: time.Second}
		})
		if !Temporary(err) || attempts != PublishAttempts {
			t.Fatalf("attempts=%d, err=%v", attempts, err)
		}
	})
}

func TestRetriesWaitAsLongAsThePlatformAsks(t *testing.T) {
	for _, tc := range []struct {
		name          string
		asked, waited time.Duration
	}{
		{"for a short pause", longestPause, longestPause},
		{"for a long pause", longestPause + time.Second, 0}, // it belongs to the queue, where the other channels go on
	} {
		for name, repeat := range map[string]func(context.Context, func() error) error{
			"request": Retry,
			"publication": func(ctx context.Context, fn func() error) error {
				_, err := RetryPublish(ctx, func() ([]string, error) { return nil, fn() })

				return err
			},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start, limited := time.Now(), true
					err := repeat(t.Context(), func() error {
						if !limited {
							return nil
						}
						limited = false

						return &Rejection{Message: "429", Delay: tc.asked}
					})
					if (err == nil) != (tc.waited > 0) || time.Since(start) != tc.waited {
						t.Fatalf("after %s: %v", time.Since(start), err)
					}
				})
			})
		}
	}
}

// Anything else may come after the message has been published.
func TestOnlyAClientErrorProvesARefusal(t *testing.T) {
	for status, want := range map[int]bool{200: false, 302: false, 400: true, 401: true, 408: false, 429: true, 499: true, 500: false, 502: false} {
		if got := Refused(status); got != want {
			t.Errorf("%d: %t", status, got)
		}
	}
}

func TestErrorKinds(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		err                        error
		rejected, temporary, final bool
	}{
		{"rate limit", &Rejection{Message: "429", Delay: time.Second}, true, true, false},
		{"bad request", &Rejection{Message: "400"}, true, false, true},
		{"unprocessed video", &Rejection{Message: "not ready", Delay: time.Second, Processing: true}, true, false, false},
		{"platform is down", Unsent(errors.New("connection refused")), true, true, false},
		{"broken file", Final(errors.New("too big")), false, false, true},
		{"lost response", errors.New("EOF"), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fmt.Errorf("wrapped: %w", tc.err)
			if errors.Is(err, ErrRejected) != tc.rejected || Temporary(err) != tc.temporary || IsFinal(err) != tc.final {
				t.Fatalf("rejected=%t temporary=%t final=%t", errors.Is(err, ErrRejected), Temporary(err), IsFinal(err))
			}
		})
	}
}
