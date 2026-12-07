package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPublicMediaDialReportsWhenNoPublicAddressExists(t *testing.T) {
	conn, err := dialPublicMedia(t.Context(), "tcp", "127.0.0.1:443")
	if conn != nil {
		_ = conn.Close()
		t.Fatal("private address must not be dialed")
	}
	if err == nil || !strings.Contains(err.Error(), "нет публичного адреса") {
		t.Fatalf("missing public-address diagnosis: %v", err)
	}
}

func TestPublicMediaDialPreservesCancellationCause(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conn, err := dialPublicMedia(ctx, "tcp", "1.1.1.1:443")
	if conn != nil {
		_ = conn.Close()
		t.Fatal("cancelled dial must not connect")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dial cancellation cause lost: %v", err)
	}
}

func TestEmbeddedRootVerifiesTheMaxChain(t *testing.T) {
	transport, err := maxTransport()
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
}

func TestMaxPublicationWaitsForVideoProcessing(t *testing.T) {
	const notReady = `{"code":"attachment.not.ready","message":"Key: errors.process.attachment.video.not.processed"}`
	for _, tc := range []struct {
		name     string
		ready    time.Duration // when MAX finishes processing; 0 means never
		attempts int
		waited   time.Duration
		sent     bool
	}{
		{"processed after three minutes", 3 * time.Minute, 10, 3 * time.Minute, true},
		{"never processed", 0, 24, processingWait, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				attempts := 0
				client := &maxClient{baseURL: "https://max.example", publish: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						_ = req.Body.Close()
						attempts++
						status, body := http.StatusBadRequest, notReady
						if tc.ready > 0 && time.Since(start) >= tc.ready {
							status, body = http.StatusOK, `{"message":{"body":{"mid":"mid.video"}}}`
						}

						return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
					}),
				}}
				ids, err := retryPublish(t.Context(), func() ([]string, error) {
					return client.send(t.Context(), -42, "", []attachment{{kind: "video", token: "video-token"}}, false)
				})
				if sent := err == nil && len(ids) == 1; sent != tc.sent {
					t.Fatalf("sent=%t, want %t: ids=%v, err=%v", sent, tc.sent, ids, err)
				}
				if !tc.sent && !errors.Is(err, errRejected) {
					t.Fatalf("unprocessed video must stay a confirmed rejection: %v", err)
				}
				if waited := time.Since(start); attempts != tc.attempts || waited != tc.waited {
					t.Fatalf("attempts=%d waited=%s, want %d and %s", attempts, waited, tc.attempts, tc.waited)
				}
			})
		})
	}
}

func TestPublishStopsRateLimitRetriesAfterFiveAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		_, err := retryPublish(t.Context(), func() ([]string, error) {
			attempts++

			return nil, &publishError{message: "429", delay: time.Second}
		})
		if !errors.Is(err, errRejected) || attempts != publishAttempts {
			t.Fatalf("attempts=%d, err=%v", attempts, err)
		}
	})
}
