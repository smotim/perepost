package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

func pngFixture(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}

	return out.Bytes()
}

func onDisk(t *testing.T, kind post.Kind, data []byte) post.Attached {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	return post.Attached{Kind: kind, Name: "original", Path: path, Size: int64(len(data))}
}

func TestMediaTelegramWouldRefuseIsSentAsADocument(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind post.Kind
		data []byte
		want post.Kind
	}{
		{"PNG", post.Image, pngFixture(t, 1, 1), post.Image},
		{"wide photo", post.Image, pngFixture(t, 120, 1), post.File},
		{"unknown image", post.Image, []byte("TIFF or HEIC"), post.File},
		{"GIF", post.Image, []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00"), post.File},
		{"MP4", post.Video, []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), post.Video},
		{"fallback WebM", post.Video, []byte("\x1a\x45\xdf\xa3webm"), post.File},
		{"audio", post.Audio, []byte("ogg"), post.Audio},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := onDisk(t, tc.kind, tc.data)
			got, err := (&Client{}).Upload(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != tc.want || got.File.Path != file.Path || got.File.Size != file.Size {
				t.Fatalf("got %+v", got)
			}
			if data, err := os.ReadFile(file.Path); err != nil || !bytes.Equal(data, tc.data) {
				t.Fatal("original bytes changed")
			}
		})
	}
}

func TestPhotoGeometryAndSizeLimits(t *testing.T) {
	for _, tc := range []struct {
		w, h int
		fits bool
	}{{5000, 5000, true}, {6000, 6000, false}, {20, 1, true}, {21, 1, false}, {1, 20, true}, {1, 21, false}, {0, 10, false}} {
		if got := photoFits(tc.w, tc.h); got != tc.fits {
			t.Fatalf("%dx%d fits=%t", tc.w, tc.h, got)
		}
	}
	file := onDisk(t, post.Image, pngFixture(t, 1, 1))
	for size, want := range map[int64]post.Kind{photoLimit: post.Image, photoLimit + 1: post.File} {
		file.Size = size
		if got, err := (&Client{}).Upload(t.Context(), file); err != nil || got.Kind != want {
			t.Fatalf("image of %d bytes: %+v %v", size, got, err)
		}
	}
}

func uploads(kinds ...post.Kind) []post.Upload {
	list := make([]post.Upload, len(kinds))
	for i, kind := range kinds {
		list[i] = post.Upload{Kind: kind, SourceID: fmt.Sprint(i)}
	}

	return list
}

func TestComposeKeepsOrderAndGroupsAlbums(t *testing.T) {
	kinds := append(slices.Repeat([]post.Kind{post.Image}, 11), post.File, post.Video, post.Audio)
	text := post.NewRichText(strings.Repeat("я", captionLimit+10), nil)
	messages := (&Client{}).Compose(text, uploads(kinds...), true)
	var sizes []int
	for i, m := range messages {
		sizes = append(sizes, len(m.Media))
		if m.Quiet != (i > 0) {
			t.Errorf("message %d: quiet=%t", i, m.Quiet)
		}
		if want := max(1, len(m.Media)); len(m.Copies) != want {
			t.Errorf("message %d: %d copies, want %d", i, len(m.Copies), want)
		}
	}
	if !slices.Equal(sizes, []int{10, 1, 1, 1, 1, 0}) {
		t.Fatalf("grouped as %v", sizes)
	}
	last := messages[len(messages)-1]
	if messages[0].Text+last.Text != plain(text) || messages[0].Copies[0] != post.CopyCaption || messages[1].Copies[0] != post.CopyMedia || last.Copies[0] != post.CopyText {
		t.Fatalf("got %+v", messages)
	}
}

// Subscribers hear about a post once, and never about the parts an edit adds.
func TestOnlyTheFirstMessageNotifies(t *testing.T) {
	long := post.NewRichText(strings.Repeat("я", 2*textLimit+1), nil)
	quiet := func(messages []post.Message) []bool {
		got := make([]bool, len(messages))
		for i, m := range messages {
			got[i] = m.Quiet
		}

		return got
	}
	c := &Client{}
	if got := quiet(c.Compose(long, nil, true)); !slices.Equal(got, []bool{false, true, true}) {
		t.Errorf("a new text: quiet %v", got)
	}
	if _, texts := c.Revise(long, false, true); !slices.Equal(quiet(texts), []bool{true, true, true}) {
		t.Errorf("an edited text: quiet %v", quiet(texts))
	}
}

func TestReviseMatchesTheLayoutOfCompose(t *testing.T) {
	text := post.NewRichText(strings.Repeat("слово ", 1500), nil)
	c := &Client{}
	composed := c.Compose(text, uploads(post.Image), true)
	caption, texts := c.Revise(text, true, true)
	got := []string{caption.Text}
	for _, m := range texts {
		got = append(got, m.Text)
	}
	var want []string
	for _, m := range composed {
		want = append(want, m.Text)
	}
	if !slices.Equal(got, want) || len(want) != 3 {
		t.Fatalf("revised into %d parts, composed of %d", len(got), len(want))
	}
	if _, texts := c.Revise(text, false, true); len(texts) != 3 || len(texts[0].Text) <= len(caption.Text) {
		t.Fatalf("without a caption the first part has the full length: %d parts", len(texts))
	}
}

func TestPartCutsAtSpacesAndShiftsEntities(t *testing.T) {
	text := post.NewRichText("  первая строка\nвторая строка", []post.Entity{
		{Type: models.MessageEntityTypeBold, Offset: 2, Length: 6}, {Type: models.MessageEntityTypeItalic, Offset: 9, Length: 13},
	})
	first, entities, next := part(text, 0, 16)
	if first != "первая строка" || len(entities) != 2 || entities[0].Offset != 0 || entities[1].Offset != 7 || entities[1].Length != 6 {
		t.Fatalf("first part %q, %+v", first, entities)
	}
	second, entities, next := part(text, next, 16)
	if second != "вторая строка" || len(entities) != 1 || entities[0].Offset != 0 || entities[0].Length != 6 || next != len(text.Units) {
		t.Fatalf("second part %q, %+v, next %d", second, entities, next)
	}
	// An emoji is two units: neither half may go to another part.
	emoji := post.NewRichText(strings.Repeat("🎤", 5), nil)
	if first, _, next := part(emoji, 0, 3); first != "🎤" || next != 2 {
		t.Fatalf("got %q, next %d", first, next)
	}
	// A line break is better than a space, and a space is better than half of a word.
	for source, want := range map[string]string{"aaaaaa bb\nc dddd": "aaaaaa bb", "aaaaaa bb c dddd": "aaaaaa bb c"} {
		if first, _, _ := part(post.NewRichText(source, nil), 0, 13); first != want {
			t.Fatalf("got %q, want %q", first, want)
		}
	}
	// Markup that ends at the border leaves nothing for the next part.
	bold := post.NewRichText("ab cd", []post.Entity{{Type: models.MessageEntityTypeBold, Length: 3}})
	if _, entities, _ := part(bold, 2, 3); len(entities) != 0 {
		t.Fatalf("got %+v", entities)
	}
}

// fields reads the parameters of a request in either form.
func fields(t *testing.T, req *http.Request) map[string]string {
	t.Helper()
	got := map[string]string{}
	if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/") {
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		for key, values := range req.MultipartForm.Value {
			got[key] = values[0]
		}

		return got
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	for key, value := range body {
		got[key] = string(value)
	}

	return got
}

// Every method has its own names for a text and its markup. A mistake in them
// costs a post its formatting, and Telegram says nothing.
func TestMarkupIsSentWithItsText(t *testing.T) {
	send := func(kinds ...post.Kind) func(*Client, post.Message) error {
		return func(c *Client, m post.Message) error {
			for _, kind := range kinds {
				m.Media = append(m.Media, post.Upload{Kind: kind, File: post.Attached{Name: "file", Data: []byte("data"), Size: 4}})
			}
			_, err := c.Send(t.Context(), channel.Key, m)

			return err
		}
	}
	edit := func(kind post.CopyKind) func(*Client, post.Message) error {
		return func(c *Client, m post.Message) error {
			return c.Edit(t.Context(), channel.Key, post.Copy{ID: "1", Kind: kind}, m)
		}
	}
	for _, tc := range []struct {
		method, text, markup string
		do                   func(*Client, post.Message) error
	}{
		{"sendMessage", "text", "entities", send()},
		{"sendPhoto", "caption", "caption_entities", send(post.Image)},
		{"sendVideo", "caption", "caption_entities", send(post.Video)},
		{"sendDocument", "caption", "caption_entities", send(post.File)},
		{"sendMediaGroup", "caption", "caption_entities", send(post.Image, post.Video)},
		{"editMessageText", "text", "entities", edit(post.CopyText)},
		{"editMessageCaption", "caption", "caption_entities", edit(post.CopyCaption)},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got map[string]string
			c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
				got = fields(t, req)
				if quiet := got["disable_notification"]; method != tc.method || quiet != "true" && strings.HasPrefix(method, "send") {
					t.Errorf("%s, disable_notification %q", method, quiet)
				}
				if method != "sendMediaGroup" {
					fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)

					return
				}
				var album []map[string]json.RawMessage // the first caption is that of the whole album
				if err := json.Unmarshal([]byte(got["media"]), &album); err != nil || len(album) != 2 || album[1]["caption"] != nil {
					t.Fatalf("album %s, %v", got["media"], err)
				}
				if kinds := fmt.Sprintf("%s %s", album[0]["type"], album[1]["type"]); kinds != `"photo" "video"` {
					t.Errorf("album of %s", kinds)
				}
				for key, value := range album[0] {
					got[key] = string(value)
				}
				fmt.Fprint(w, `{"ok":true,"result":[{"message_id":1},{"message_id":2}]}`)
			})
			m := post.Message{Text: "🙂 test", Quiet: true, Entities: []post.Entity{{Type: models.MessageEntityTypeBold, Offset: 3, Length: 4}}}
			if err := tc.do(c, m); err != nil {
				t.Fatal(err)
			}
			if strings.Trim(got[tc.text], `"`) != m.Text || got[tc.markup] != `[{"type":"bold","offset":3,"length":4}]` {
				t.Errorf("text %q, markup %q", got[tc.text], got[tc.markup])
			}
			m.Entities = nil
			if err := tc.do(c, m); err != nil {
				t.Fatal(err)
			}
			if markup, ok := got[tc.markup]; ok {
				t.Errorf("markup %q of a plain text", markup)
			}
		})
	}
}

func TestWidePhotoStillDeliversCaptionAndFollowingText(t *testing.T) {
	var methods, texts []string
	c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
		methods = append(methods, method)
		if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/") {
			if err := req.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			defer func() { _ = req.MultipartForm.RemoveAll() }()
			texts = append(texts, req.FormValue("caption"))
		} else {
			var body struct{ Text string }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			texts = append(texts, body.Text)
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, len(methods))
	})
	upload, err := c.Upload(t.Context(), onDisk(t, post.Image, pngFixture(t, 120, 1)))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("я", 1500)
	var ids []string
	for _, m := range c.Compose(post.NewRichText(text, nil), []post.Upload{upload}, true) {
		sent, err := c.Send(t.Context(), channel.Key, m)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sent...)
	}
	if !slices.Equal(methods, []string{"sendDocument", "sendMessage"}) || strings.Join(texts, "") != text || !slices.Equal(ids, []string{"1", "2"}) {
		t.Fatalf("methods %v, ids %v, text lengths %d", methods, ids, len(strings.Join(texts, "")))
	}
}

// After an album whose ids are incomplete it is unknown what was published,
// but the known ids are kept to recognize the echo.
func TestAlbumWithMissingIDsIsAnUnknownOutcome(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
		if err := req.ParseMultipartForm(1 << 20); err != nil || method != "sendMediaGroup" {
			t.Errorf("%s: %v", method, err)
		}
		fmt.Fprint(w, `{"ok":true,"result":[{"message_id":11}]}`)
	})
	photo := post.Attached{Kind: post.Image, Name: "photo.png", Data: pngFixture(t, 1, 1)}
	photo.Size = int64(len(photo.Data))
	m := post.Message{Media: []post.Upload{{Kind: post.Image, File: photo}, {Kind: post.Image, File: photo}}}
	ids, err := c.Send(t.Context(), channel.Key, m)
	if err == nil || errors.Is(err, post.ErrRejected) || !slices.Equal(ids, []string{"11"}) {
		t.Fatalf("ids %v, %v", ids, err)
	}
}

func TestOldCopiesReplaceStaleContentsWhenDeletionIsForbidden(t *testing.T) {
	for _, kind := range []post.CopyKind{post.CopyText, post.CopyCaption, post.CopyMedia} {
		t.Run(string(kind), func(t *testing.T) {
			edit, field := "editMessageCaption", "caption"
			if kind == post.CopyText {
				edit, field = "editMessageText", "text"
			}
			var calls []string
			c := testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
				calls = append(calls, method)
				if method == "deleteMessage" {
					refuse(w, http.StatusBadRequest, "Bad Request: message can't be deleted for everyone")

					return
				}
				var payload map[string]json.RawMessage
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || string(payload[field]) != `"Содержимое удалено."` {
					t.Errorf("payload %s, %v", payload[field], err)
				}
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			})
			if err := c.Delete(t.Context(), channel.Key, post.Copy{ID: "123", Kind: kind}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(calls, []string{"deleteMessage", edit}) {
				t.Fatalf("calls %v", calls)
			}
		})
	}
}

func TestRemovalThatDidNotWorkIsAnError(t *testing.T) {
	const tooOld = "Bad Request: message can't be deleted for everyone"
	for name, tc := range map[string]struct {
		deletion, edit string // refusals; empty: Telegram answers false
		removed        bool
	}{
		"not confirmed":                        {},
		"an old copy is already gone":          {tooOld, "Bad Request: message to edit not found", true},
		"an old copy keeps its stale contents": {tooOld, "Bad Request: message can't be edited", false},
	} {
		c := testClient(t, func(w http.ResponseWriter, method string, _ *http.Request) {
			refusal := tc.edit
			if method == "deleteMessage" {
				refusal = tc.deletion
			}
			if refusal == "" {
				fmt.Fprint(w, `{"ok":true,"result":false}`)

				return
			}
			refuse(w, http.StatusBadRequest, refusal)
		})
		if err := c.Delete(t.Context(), channel.Key, post.Copy{ID: "123", Kind: post.CopyText}); (err == nil) != tc.removed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRemovalDuringAnOutageIsNotGivenUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) {
		cancel() // one attempt is enough
		refuse(w, http.StatusBadGateway, "Bad Gateway")
	})
	if err := c.Delete(ctx, channel.Key, post.Copy{ID: "123", Kind: post.CopyText}); err == nil || post.IsFinal(err) {
		t.Fatalf("got %v", err)
	}
}

func TestEditAndDeleteAnswers(t *testing.T) {
	edit := func(c *Client) error {
		return c.Edit(t.Context(), channel.Key, post.Copy{ID: "123", Kind: post.CopyText}, post.Message{Text: "edit"})
	}
	remove := func(c *Client) error {
		return c.Delete(t.Context(), channel.Key, post.Copy{ID: "123", Kind: post.CopyText})
	}
	for _, tc := range []struct {
		name, answer string
		do           func(*Client) error
		missing      bool
		want         string // empty: success
	}{
		{"same text", "Bad Request: message is not modified", edit, false, ""},
		{"edit a missing copy", "Bad Request: message to edit not found", edit, true, "not found"},
		{"edit is forbidden", "Bad Request: message can't be edited", edit, false, "can't be edited"},
		{"delete a missing copy", "Bad Request: message to delete not found", remove, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := testClient(t, func(w http.ResponseWriter, _ string, _ *http.Request) {
				calls++
				refuse(w, http.StatusBadRequest, tc.answer)
			})
			err := tc.do(c)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) || errors.Is(err, post.ErrCopyMissing) != tc.missing {
				t.Fatalf("got %v", err)
			}
			if calls != 1 {
				t.Fatalf("%d calls: a refusal is not repeated and leaves no tombstone", calls)
			}
		})
	}
}
