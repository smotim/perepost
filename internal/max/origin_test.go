package max

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"unicode/utf16"

	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

func plain(t post.RichText) string { return string(utf16.Decode(t.Units)) }

func parse(t *testing.T, payload string) post.Content {
	t.Helper()
	content, ok, err := (&Client{}).Parse(channel, [][]byte{[]byte(payload)})
	if !ok || err != nil {
		t.Fatalf("parse: ok=%t, %v", ok, err)
	}

	return content
}

func TestHeadingsHighlightsAndMentionsKeepUTF16Offsets(t *testing.T) {
	text := "🙂 Заголовок имя акцент"
	body := messageBody{Text: text, Markup: []markup{
		{Type: "strong", From: 0, Length: 2},
		{Type: "heading", From: 3, Length: 9},
		{Type: "user_mention", From: 13, Length: 3, UserLink: "@some_user"},
		{Type: "highlighted", From: 17, Length: 6},
	}}
	if got, want := body.richText().Entities, []post.Entity{
		entity(models.MessageEntityTypeBold, 0, 2),
		entity(models.MessageEntityTypeBold, 3, 9),
		{Type: models.MessageEntityTypeTextLink, Offset: 13, Length: 3, URL: "https://max.ru/some_user"},
		entity(models.MessageEntityTypeUnderline, 17, 6),
	}; !slices.Equal(got, want) {
		t.Fatalf("entities %+v", got)
	}
	// An ID belongs to MAX, not Telegram. Keep the name without fabricating
	// a Telegram user mention or converting an unsafe user_link to a URL.
	body.Markup = []markup{{Type: "user_mention", From: 13, Length: 3, UserLink: "user/../bad", URL: "https://example.org/pretend"}}
	if got := body.richText(); len(got.Entities) != 0 || plain(got) != text {
		t.Fatalf("invalid mention mapping: %+v", got)
	}
}

func TestBrokenMarkupIsIgnored(t *testing.T) {
	body := messageBody{Text: "🙂 text", Markup: []markup{
		{Type: "strong", From: -1, Length: 2}, {Type: "strong", From: 100, Length: 1}, {Type: "strong", From: 3, Length: 100},
		{Type: "strong", From: 3, Length: 0}, {Type: "strong", From: 1, Length: 2}, {Type: "strong", From: 0, Length: 1}, // half of the emoji
		{Type: "link", From: 3, Length: 4, URL: "javascript:alert(1)"}, {Type: "link", From: 3, Length: 4, URL: "ftp://example.org/a"},
		{Type: "unknown", From: 3, Length: 4},
	}}
	if got := body.richText().Entities; len(got) != 0 {
		t.Fatalf("entities %+v", got)
	}
}

func TestParseTellsMediaFromLostContent(t *testing.T) {
	content := parse(t, `{"url":"https://max.ru/channel/post","body":{"mid":"mid.1","text":"text","attachments":[
		{"type":"share","payload":{"url":"https://example.test"}},
		{"type":"image","payload":{"url":"https://cdn.example.ru/a","token":"image-token"}},
		{"type":"file","filename":"program.pdf","size":7,"payload":{"url":"https://cdn.example.ru/b"}}
	]}}`)
	if content.Lost || len(content.Media) != 2 {
		t.Fatalf("a link preview is not a loss: %+v", content)
	}
	image, file := content.Media[0], content.Media[1]
	if image.Kind != post.Image || image.ID != "image-token" || image.SourceID != "mid.1:1" || image.Owner != "mid.1" || image.Name != "" ||
		file.Kind != post.File || file.Name != "program.pdf" || file.Size != 7 || file.SourceID != "mid.1:2" {
		t.Fatalf("media %+v", content.Media)
	}
	if content.Ref != "https://max.ru/channel/post" || len(content.Link.Entities) != 1 || content.Link.Entities[0].URL != content.Ref {
		t.Fatalf("link %+v", content)
	}

	content = parse(t, `{"body":{"mid":"mid.2","attachments":[{"type":"sticker"}]}}`)
	if !content.Lost || content.Empty() || len(content.Link.Units) != 0 || !strings.Contains(content.Ref, "mid.2") {
		t.Fatalf("sticker: %+v", content)
	}
}

func TestForwardedPostTakesTheOriginalContents(t *testing.T) {
	content := parse(t, `{"body":{"mid":"mid.1","text":"comment"},"link":{"type":"forward","message":{"mid":"mid.0","text":"original",
		"attachments":[{"type":"video","payload":{"url":"https://cdn.example.ru/v","token":"video-token"}}]}}}`)
	if plain(content.Text) != "comment\n\noriginal" || !content.Lost || len(content.Media) != 1 {
		t.Fatalf("got %+v", content)
	}
	if m := content.Media[0]; m.Owner != "" || m.SourceID != "mid.1:0" {
		t.Fatalf("a forwarded message cannot be read by its id: %+v", m)
	}
}

func TestParseKeepsWhatItUnderstands(t *testing.T) {
	c := &Client{}
	content, ok, err := c.Parse(channel, [][]byte{[]byte(`{"recipient":{"chat_id":-42,"post_id":123},"body":{"mid":"mid.1","text":"keep MAX text"}}`)})
	if !ok || err == nil || plain(content.Text) != "keep MAX text" {
		t.Fatalf("known fields were lost: ok=%t, %+v, %v", ok, content, err)
	}
	if _, ok, err := c.Parse(channel, [][]byte{[]byte(`{"body":`)}); ok || err == nil {
		t.Fatalf("nothing was understood: ok=%t, %v", ok, err)
	}
}

// cdn serves attachments over HTTPS to the media client of c.
func cdn(t *testing.T, c *Client, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	c.media = server.Client() // the real one connects to public addresses only

	return server.URL
}

func TestFetchSavesTheAttachmentToDisk(t *testing.T) {
	c := testClient(t, http.NotFound)
	address := cdn(t, c, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="../../dir/program.pdf"`)
		fmt.Fprint(w, "contents")
	})
	got, err := c.Fetch(t.Context(), post.Media{URL: address, Kind: post.File, SourceID: "mid.1:0"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(got.Path); err != nil || string(data) != "contents" || got.Size != 8 || got.Name != "program.pdf" || got.SourceID != "mid.1:0" {
		t.Fatalf("got %+v, %q, %v", got, data, err)
	}
	if err := got.Remove(); err != nil {
		t.Fatal(err)
	}
}

func TestFileName(t *testing.T) {
	for _, tc := range []struct {
		kind               post.Kind
		posted, served, as string
	}{
		{post.File, "report.pdf", "3f2a.bin", "report.pdf"},
		{post.File, "file", "3f2a.bin", "file"}, // a name like any other
		{post.File, "", "../../dir/program.pdf", "program.pdf"},
		{post.File, "C:\\dir\\от\x00чёт.pdf", "", "отчёт.pdf"},
		{post.File, "..", "program.pdf", "program.pdf"},
		{post.Video, "/", ".", "video.mp4"},
		{post.Image, "", "", "photo.jpg"},
	} {
		header := http.Header{"Content-Disposition": {mime.FormatMediaType("attachment", map[string]string{"filename": tc.served})}}
		if got := fileName(post.Media{Kind: tc.kind, Name: tc.posted}, header); got != tc.as {
			t.Errorf("%q in the post, %q from the server: %q", tc.posted, tc.served, got)
		}
	}
}

func TestFetchRefusesOversizedFilesAndLeavesNoTraces(t *testing.T) {
	for _, announced := range []bool{true, false} {
		c := testClient(t, http.NotFound)
		size := 100
		address := cdn(t, c, func(w http.ResponseWriter, _ *http.Request) {
			if !announced {
				w.(http.Flusher).Flush() // chunked: the size is unknown until the end
			}
			fmt.Fprint(w, strings.Repeat("x", size))
		})
		got, err := c.Fetch(t.Context(), post.Media{URL: address, Kind: post.File, Size: 100}, 100)
		if err != nil || got.Size != 100 {
			t.Fatalf("announced=%t: a file at the limit: %+v, %v", announced, got, err)
		}
		if err := got.Remove(); err != nil {
			t.Fatal(err)
		}
		size++
		if _, err := c.Fetch(t.Context(), post.Media{URL: address, Kind: post.File}, 100); !errors.Is(err, errMediaSize) || !post.IsFinal(err) {
			t.Fatalf("announced=%t: %v", announced, err)
		}
		if entries, err := os.ReadDir(c.mediaDir); err != nil || len(entries) != 0 {
			t.Fatalf("temporary files remain: %v, %v", entries, err)
		}
	}
}

// Part of a file must never pass for the whole one.
func TestFetchRepeatsAnInterruptedDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answers := []struct {
			status int
			body   io.Reader
		}{
			{http.StatusServiceUnavailable, http.NoBody},
			{http.StatusTooManyRequests, http.NoBody},
			{http.StatusOK, io.MultiReader(strings.NewReader("cont"), iotest.ErrReader(io.ErrUnexpectedEOF))},
			{http.StatusOK, strings.NewReader("contents")},
		}
		c := &Client{mediaDir: t.TempDir(), media: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			next := answers[0]
			answers = answers[1:]

			return &http.Response{StatusCode: next.status, ContentLength: -1, Body: io.NopCloser(next.body)}, nil
		})}}
		got, err := c.Fetch(t.Context(), post.Media{URL: "https://cdn.example.ru/a", Kind: post.File}, 100)
		if err != nil || len(answers) != 0 {
			t.Fatalf("%d answers left: %v", len(answers), err)
		}
		if data, err := os.ReadFile(got.Path); err != nil || string(data) != "contents" {
			t.Fatalf("got %q, %v", data, err)
		}
		if entries, err := os.ReadDir(c.mediaDir); err != nil || len(entries) != 1 {
			t.Fatalf("temporary files remain: %v, %v", entries, err)
		}
	})
}

func TestFetchRefreshesAnExpiredLinkOnce(t *testing.T) {
	var address string
	refreshed := 0
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/messages/mid.1" {
			t.Errorf("unexpected %s", req.URL.Path)
		}
		refreshed++
		fmt.Fprintf(w, `{"body":{"mid":"mid.1","attachments":[{"type":"image","payload":{"url":%q}},{"type":"image","payload":{"url":%q}}]}}`, address+"/other", address+"/fresh")
	})
	var requests []string
	address = cdn(t, c, func(w http.ResponseWriter, req *http.Request) {
		requests = append(requests, req.URL.Path)
		if req.URL.Path != "/fresh" {
			w.WriteHeader(http.StatusForbidden)

			return
		}
		fmt.Fprint(w, "photo")
	})
	expired := post.Media{URL: address + "/expired", Kind: post.Image, Owner: "mid.1", Index: 1}
	got, err := c.Fetch(t.Context(), expired, 100)
	if err != nil || got.Size != 5 || refreshed != 1 || !slices.Equal(requests, []string{"/expired", "/fresh"}) {
		t.Fatalf("got %+v, %v; requests %v, refreshed %d times", got, err, requests, refreshed)
	}
	expired.Owner = "" // a forwarded message has nowhere to take a fresh link from
	if _, err := c.Fetch(t.Context(), expired, 100); !post.IsFinal(err) || refreshed != 1 {
		t.Fatalf("got %v, refreshed %d times", err, refreshed)
	}
}

func TestExpiredLinkIsAskedForAgainWhileMaxIsBusy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(w http.ResponseWriter)
		lost   bool
	}{
		{"busy", func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "60") // longer than Fetch waits by itself
			refuse(w, http.StatusTooManyRequests, "too.many.requests", "Too many requests")
		}, false},
		{"the post is deleted", func(w http.ResponseWriter) { refuse(w, http.StatusNotFound, "not.found", "Message not found") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { tc.answer(w) })
			address := cdn(t, c, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
			_, err := c.Fetch(t.Context(), post.Media{URL: address, Kind: post.File, Owner: "mid.1"}, 100)
			if err == nil || post.IsFinal(err) != tc.lost || errors.Is(err, errMediaExpired) != tc.lost {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// MAX sends the id of a post now as a string, now as a number.
func TestLinksAreRefreshedFromAPartlyUnderstoodMessage(t *testing.T) {
	var address string
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"recipient":{"post_id":123},"body":{"mid":"mid.1","attachments":[{"type":"file","payload":{"url":%q}}]}}`, address+"/fresh")
	})
	address = cdn(t, c, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/fresh" {
			w.WriteHeader(http.StatusForbidden)
		}
	})
	if _, err := c.Fetch(t.Context(), post.Media{URL: address + "/expired", Kind: post.File, Owner: "mid.1"}, 100); err != nil {
		t.Fatal(err)
	}
}

func TestFetchTakesTheBestVideoQuality(t *testing.T) {
	var address string
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/videos/known" {
			fmt.Fprintf(w, `{"urls":{"mp4_480":%q,"mp4_720":%q}}`, address+"/480", address+"/720")

			return
		}
		refuse(w, http.StatusNotFound, "not.found", "Video not found")
	})
	var requests []string
	address = cdn(t, c, func(w http.ResponseWriter, req *http.Request) { requests = append(requests, req.URL.Path) })
	for _, m := range []post.Media{{ID: "known", Kind: post.Video}, {ID: "unknown", Kind: post.Video}, {ID: "known", Kind: post.Image}} {
		m.URL = address + "/message"
		if _, err := c.Fetch(t.Context(), m, 100); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(requests, []string{"/720", "/message", "/message"}) {
		t.Fatalf("requests %v", requests)
	}
}

func TestFetchRefusesWithoutARequest(t *testing.T) {
	c := testClient(t, http.NotFound)
	c.media = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request to %s", req.URL)

		return nil, errors.New("unexpected request")
	})}
	for _, address := range []string{"", "http://cdn.example.ru/a", "file:///etc/passwd", "https://user:password@cdn.example.ru/a", "https://"} {
		if _, err := c.Fetch(t.Context(), post.Media{URL: address, Kind: post.File}, 100); !post.IsFinal(err) {
			t.Errorf("%q: %v", address, err)
		}
	}
	for _, tc := range []struct{ size, limit int64 }{{101, 100}, {0, 0}} { // the other files may have taken the whole limit
		if _, err := c.Fetch(t.Context(), post.Media{URL: "https://cdn.example.ru/a", Kind: post.File, Size: tc.size}, tc.limit); !errors.Is(err, errMediaSize) {
			t.Errorf("%d of %d: %v", tc.size, tc.limit, err)
		}
	}
}
