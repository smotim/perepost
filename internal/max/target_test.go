package max

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

func TestMediaLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		media post.Media
		valid bool
	}{
		{"video at limit", post.Media{Kind: post.Video, Size: 250_000_000}, true},
		{"large video", post.Media{Kind: post.Video, Size: 250_000_001}, false},
		{"large audio", post.Media{Kind: post.Audio, Size: 256_000_001}, false},
		{"long voice", post.Media{Kind: post.Audio, Size: 100, Duration: 3601}, false},
		{"voice at duration limit", post.Media{Kind: post.Audio, Size: 100, Duration: 3600}, true},
		{"image at limit", post.Media{Kind: post.Image, Size: 50_000_000, Width: 7680, Height: 7680}, true},
		{"large image", post.Media{Kind: post.Image, Size: 50_000_001}, false},
		{"wide image", post.Media{Kind: post.Image, Size: 100, Width: 7681}, false},
		{"tall image", post.Media{Kind: post.Image, Size: 100, Height: 7681}, false},
		{"large document", post.Media{Kind: post.File, Size: 4_000_000_001}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&Client{}).Accept(tc.media)
			if (err == nil) != tc.valid || err != nil && (!errors.Is(err, errMediaInvalid) || !post.IsFinal(err)) {
				t.Fatalf("valid=%t err=%v", tc.valid, err)
			}
		})
	}
}

func pngFixture(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}

	return out.Bytes()
}

func TestUploadChecksTheContentsAndNotTheName(t *testing.T) {
	var uploads []string
	var address string
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/uploads" {
			fmt.Fprintf(w, `{"url":"%s/upload/%s?sig=secret","token":"video-token"}`, address, req.URL.Query().Get("type"))

			return
		}
		file, header, err := req.FormFile("data")
		if err != nil {
			t.Error(err)

			return
		}
		data, _ := io.ReadAll(file)
		uploads = append(uploads, fmt.Sprintf("%s %s %d", strings.TrimPrefix(req.URL.Path, "/upload/"), header.Filename, len(data)))
		fmt.Fprint(w, `{"token":"file-token","photos":{"a":{"token":"image-token"}}}`)
	})
	address = c.baseURL
	const mp4 = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"
	photo := string(pngFixture(t, 1, 1))
	for _, tc := range []struct {
		kind  post.Kind
		name  string
		data  string
		want  post.Kind
		token string
	}{
		{post.Video, "renamed.mp4", "GIF89a", post.Image, "image-token"},
		{post.Image, "animation.gif", mp4, post.Video, "video-token"},
		{post.Image, "photo.png", photo, post.Image, "image-token"},
		{post.Video, "video.mp4", mp4, post.Video, "video-token"},
		{post.File, "archive.zip", "PK", post.File, "file-token"},
	} {
		got, err := c.Upload(t.Context(), post.Attached{Kind: tc.kind, Name: tc.name, SourceID: "id", Size: int64(len(tc.data)), Data: []byte(tc.data)})
		if err != nil || got.Kind != tc.want || got.Token != tc.token || got.SourceID != "id" {
			t.Fatalf("%s: %+v, %v", tc.name, got, err)
		}
	}
	if want := []string{"image renamed.gif 6", "video animation.mp4 24", fmt.Sprintf("image photo.png %d", len(photo)), "video video.mp4 24", "file archive.zip 2"}; !slices.Equal(uploads, want) {
		t.Fatalf("uploads %q", uploads)
	}
}

// The upload host is not the API: it can refuse a file with any page.
func TestRefusedFileIsNotUploadedAgain(t *testing.T) {
	for _, page := range []string{`{"code":"upload.error","message":"unsupported"}`, "<error>unsupported</error>"} {
		uploads := 0
		c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/uploads" {
				fmt.Fprintf(w, `{"url":"http://%s/upload?sig=secret"}`, req.Host)

				return
			}
			uploads++
			_, _ = io.Copy(io.Discard, req.Body)
			w.WriteHeader(http.StatusUnsupportedMediaType)
			fmt.Fprint(w, page)
		})
		_, err := c.Upload(t.Context(), post.Attached{Kind: post.File, Name: "a.bin", Size: 3, Data: []byte("abc")})
		if !post.IsFinal(err) || !strings.Contains(err.Error(), "415") || strings.Contains(err.Error(), "secret") || uploads != 1 {
			t.Errorf("%s: after %d uploads: %v", page, uploads, err)
		}
	}
}

func TestUploadRefusesAFileThatTurnedOutTooBig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.mp4")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(file.Truncate(250_000_001), file.Close()); err != nil {
		t.Fatal(err)
	}
	c := testClient(t, func(_ http.ResponseWriter, req *http.Request) { t.Errorf("unexpected %s", req.URL.Path) })
	for name, file := range map[string]post.Attached{
		"video": {Kind: post.Video, Path: path, Size: 250_000_001},
		"photo": {Kind: post.Image, Data: pngFixture(t, 7681, 1)}, // nobody has told the width
	} {
		if _, err := c.Upload(t.Context(), file); !errors.Is(err, errMediaInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func layout(messages []post.Message) []string {
	var got []string
	for _, m := range messages {
		line := m.Text
		for _, u := range m.Media {
			line += "+" + string(u.Kind)
		}
		got = append(got, line)
	}

	return got
}

func TestComposeSendsVisualMediaTogetherAndFilesOneByOne(t *testing.T) {
	long := strings.Repeat("я", textLimit)
	uploads := func(kinds ...post.Kind) []post.Upload {
		list := make([]post.Upload, len(kinds))
		for i, kind := range kinds {
			list[i].Kind = kind
		}

		return list
	}
	for _, tc := range []struct {
		name   string
		text   string
		media  []post.Upload
		want   []string
		copies []post.CopyKind
	}{
		{"text", "text", nil, []string{"text"}, []post.CopyKind{post.CopyText}},
		{"album", "text", uploads(post.Image, post.Video), []string{"text+image+video"}, []post.CopyKind{post.CopyCaption}},
		{"files", "text", uploads(post.File, post.File), []string{"text+file", "+file"}, []post.CopyKind{post.CopyCaption, post.CopyMedia}},
		{"everything", long + "\n\ntail", uploads(post.File, post.Image, post.Audio), []string{long + "+image", "tail", "+file", "+audio"},
			[]post.CopyKind{post.CopyCaption, post.CopyText, post.CopyMedia, post.CopyMedia}},
		{"nothing but media", "", uploads(post.Image), []string{"+image"}, []post.CopyKind{post.CopyCaption}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := (&Client{}).Compose(post.NewRichText(tc.text, nil), tc.media, true)
			var copies []post.CopyKind
			for _, m := range messages {
				copies = append(copies, m.Copies...)
			}
			if got := layout(messages); !slices.Equal(got, tc.want) || !slices.Equal(copies, tc.copies) {
				t.Fatalf("got %d messages, copies %v", len(got), copies)
			}
		})
	}
}

func TestReviseMatchesTheLayoutOfCompose(t *testing.T) {
	c := &Client{}
	text := post.NewRichText(strings.Repeat("я", textLimit)+" tail", []post.Entity{entity(models.MessageEntityTypeBold, textLimit+1, 4)})
	caption, texts := c.Revise(text, true, true)
	if caption.Text != strings.Repeat("я", textLimit) || !slices.Equal(layout(texts), []string{"<b>tail</b>"}) {
		t.Fatalf("caption of %d, texts %q", len(caption.Text), layout(texts))
	}
	if _, texts := c.Revise(text, false, true); len(texts) != 2 {
		t.Fatalf("without a caption: %d texts", len(texts))
	}
	if caption, texts := c.Revise(post.RichText{}, true, true); caption.Text != "" || len(texts) != 0 {
		t.Fatalf("an erased caption: %+v, %+v", caption, texts)
	}
}

func TestSendRequest(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		query := req.URL.Query()
		if req.Method != http.MethodPost || req.URL.Path != "/messages" || query.Get("chat_id") != "-42" || query.Get("disable_link_preview") != "true" ||
			req.Header.Get("Authorization") != "token" || req.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %s %s, %v", req.Method, req.URL, req.Header)
		}
		// MAX channels reject silent messages, including continuation parts.
		if _, ok := body["notify"]; ok || body["format"] != "html" || body["text"] != "<b>text</b>" || len(body["attachments"].([]any)) != 1 {
			t.Errorf("body %v", body)
		}
		fmt.Fprint(w, `{"message":{"body":{"mid":"mid.copy"}}}`)
	})
	ids, err := c.Send(t.Context(), channel.Key, post.Message{Text: "<b>text</b>", Quiet: true, Media: []post.Upload{{Kind: post.Image, Token: "image-token"}}})
	if err != nil || !slices.Equal(ids, []string{"mid.copy"}) {
		t.Fatalf("ids %v, %v", ids, err)
	}
}

func TestSendTellsRejectionsFromUnknownOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                string
		answer              func(w http.ResponseWriter)
		rejected, temporary bool
		message             string
	}{
		{"bad request", func(w http.ResponseWriter) { refuse(w, http.StatusBadRequest, "proto.payload", "text is too long") }, true, false,
			"MAX ответил 400 Bad Request: proto.payload: text is too long"},
		{"revoked token", func(w http.ResponseWriter) {
			refuse(w, http.StatusUnauthorized, "verify.token", "Invalid access_token")
		}, true, true, "MAX ответил 401 Unauthorized: verify.token: Invalid access_token"},
		{"server error", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, false, false, "MAX ответил 502 Bad Gateway"},
		{"lost response", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, false, false, "EOF"},
		{"no message id", func(w http.ResponseWriter) { fmt.Fprint(w, `{}`) }, false, false, "MAX не вернул mid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				tc.answer(w)
			})
			_, err := c.Send(t.Context(), channel.Key, post.Message{Text: "post"})
			if err == nil || errors.Is(err, post.ErrRejected) != tc.rejected || post.Temporary(err) != tc.temporary || calls.Load() != 1 {
				t.Fatalf("rejected=%t temporary=%t after %d calls: %v", errors.Is(err, post.ErrRejected), post.Temporary(err), calls.Load(), err)
			}
			if err.Error() != tc.message {
				t.Errorf("got %q, want %q", err, tc.message)
			}
		})
	}
}

func fakePublish(answer func(req *http.Request) (int, string)) *Client {
	return &Client{baseURL: "https://max.example", publish: &http.Client{Transport: post.PacedTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		status, body := answer(req)

		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: req}, nil
	}), 500*time.Millisecond)}}
}

func TestPublicationWaitsForVideoProcessing(t *testing.T) {
	const notReady = `{"code":"attachment.not.ready","message":"Key: errors.process.attachment.video.not.processed"}`
	for _, tc := range []struct {
		name  string
		ready time.Duration // when MAX finishes processing; 0 means never
		sent  bool
	}{
		{"processed after three minutes", 3 * time.Minute, true},
		{"never processed", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				attempts := 0
				c := fakePublish(func(*http.Request) (int, string) {
					attempts++
					if tc.ready > 0 && time.Since(start) >= tc.ready {
						return http.StatusOK, `{"message":{"body":{"mid":"mid.video"}}}`
					}

					return http.StatusBadRequest, notReady
				})
				ids, err := c.Send(t.Context(), channel.Key, post.Message{Media: []post.Upload{{Kind: post.Video, Token: "video-token"}}})
				if sent := err == nil && len(ids) == 1; sent != tc.sent {
					t.Fatalf("sent=%t, want %t: ids=%v, err=%v", sent, tc.sent, ids, err)
				}
				waited, limit := time.Since(start), tc.ready
				if !tc.sent {
					limit = post.ProcessingWait
					if !errors.Is(err, post.ErrRejected) || post.Temporary(err) || post.IsFinal(err) {
						t.Fatalf("an unprocessed video is a confirmed rejection of the video, not of the channel: %v", err)
					}
				}
				if waited < limit-30*time.Second || waited > limit+30*time.Second || attempts > 30 {
					t.Fatalf("%d attempts in %s, want about %s", attempts, waited, limit)
				}
			})
		})
	}
}

func TestEditsUseDestinationPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := fakePublish(func(*http.Request) (int, string) { return http.StatusOK, `{"success":true}` })
		for i := range 3 {
			if err := c.Edit(t.Context(), channel.Key, post.Copy{ID: "mid." + strconv.Itoa(i)}, post.Message{Text: "edit"}); err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("edits were not paced: %s", elapsed)
		}
	})
}

func TestEditKeepsTheAttachments(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || string(body["text"]) != `"new"` || body["attachments"] != nil {
			t.Errorf("body %s, %v", body, err)
		}
		fmt.Fprint(w, `{"success":true}`)
	})
	if err := c.Edit(t.Context(), channel.Key, post.Copy{ID: "mid.copy"}, post.Message{Text: "new"}); err != nil {
		t.Fatal(err)
	}
}

func TestEditAndDeleteAnswers(t *testing.T) {
	const ambiguous = `{"success":false,"code":"proto.payload","message":"Error on message edit"}`
	for _, tc := range []struct {
		name         string
		method       string
		status       int // 200 unless set
		body         string
		lookupStatus int
		lookupBody   string
		missing      bool
		reject       string
	}{
		{name: "edited", method: http.MethodPut, body: `{"success":true}`},
		{name: "deleted", method: http.MethodDelete, body: `{"success":true}`},
		{name: "missing copy on edit", method: http.MethodPut,
			body: `{"success":false,"code":"not.found","message":"Resource not found"}`, missing: true},
		{name: "missing copy on delete", method: http.MethodDelete,
			body: `{"success":false,"code":"not.found","message":"Resource not found"}`},
		{name: "missing copy on delete by status", method: http.MethodDelete, status: http.StatusNotFound,
			body: `{"code":"not.found","message":"Resource not found"}`},
		{name: "permission denied", method: http.MethodPut,
			body: `{"success":false,"code":"chat.denied","message":"Access denied"}`, reject: "chat.denied: Access denied"},
		{name: "edit refused by status", method: http.MethodPut, status: http.StatusNotFound,
			body: `{"code":"chat.not.found","message":"Chat not found"}`, reject: "404 Not Found: chat.not.found: Chat not found"},
		{name: "removal refused by status", method: http.MethodDelete, status: http.StatusForbidden,
			body: `{"code":"chat.denied","message":"Access denied"}`, reject: "403 Forbidden: chat.denied: Access denied"},
		{name: "legacy error", method: http.MethodPut,
			body: `{"success":false,"message":"Invalid request"}`, reject: "Invalid request"},
		{name: "ambiguous edit of deleted copy", method: http.MethodPut, body: ambiguous,
			lookupStatus: http.StatusNotFound, lookupBody: `{"code":"not.found","message":"Message mid.copy not found"}`, missing: true},
		{name: "ambiguous edit of existing copy", method: http.MethodPut, body: ambiguous,
			lookupStatus: http.StatusOK, lookupBody: `{"body":{"mid":"mid.copy"}}`, reject: "proto.payload: Error on message edit"},
		{name: "ambiguous edit when lookup is denied", method: http.MethodPut, body: ambiguous,
			lookupStatus: http.StatusForbidden, lookupBody: `{"code":"chat.denied","message":"Access denied"}`, reject: "Access denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
				if req.Method == http.MethodGet && req.URL.Path == "/messages/mid.copy" && tc.lookupStatus != 0 {
					w.WriteHeader(tc.lookupStatus)
					fmt.Fprint(w, tc.lookupBody)

					return
				}
				if req.Method != tc.method || req.URL.Query().Get("message_id") != "mid.copy" {
					t.Errorf("unexpected MAX request: %s %s", req.Method, req.URL)
				}
				w.WriteHeader(cmp.Or(tc.status, http.StatusOK))
				fmt.Fprint(w, tc.body)
			})
			target := post.Copy{ID: "mid.copy", Kind: post.CopyText}
			var err error
			if tc.method == http.MethodDelete {
				err = c.Delete(t.Context(), channel.Key, target)
			} else {
				err = c.Edit(t.Context(), channel.Key, target, post.Message{Text: "edit"})
			}
			switch {
			case tc.missing:
				if !errors.Is(err, post.ErrCopyMissing) {
					t.Fatalf("expected missing copy, got %v", err)
				}
			case tc.reject != "":
				if errors.Is(err, post.ErrCopyMissing) || !errors.Is(err, post.ErrRejected) || !strings.Contains(err.Error(), tc.reject) {
					t.Fatalf("expected rejection containing %q, got %v", tc.reject, err)
				}
			case err != nil:
				t.Fatal(err)
			}
		})
	}
}
