package telegram

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

func parse(t *testing.T, from post.Channel, msgs ...*models.Message) post.Content {
	t.Helper()
	payloads := make([][]byte, len(msgs))
	for i, m := range msgs {
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		payloads[i] = data
	}
	content, ok, err := (&Client{}).Parse(from, payloads)
	if !ok || err != nil {
		t.Fatalf("parse: ok=%t, %v", ok, err)
	}

	return content
}

func plain(t post.RichText) string { return string(utf16.Decode(t.Units)) }

// public is what a post says about its channel when it can be opened by a link.
var public = models.Chat{ID: channel.ID, Username: "channel"}

func TestAlbumIsOrderedAndTakesTheLargestPhoto(t *testing.T) {
	content := parse(t, channel,
		&models.Message{ID: 11, Chat: public, Video: &models.Video{FileID: "v1"}},
		&models.Message{ID: 10, Chat: public, Photo: []models.PhotoSize{{FileID: "small"}, {FileID: "big"}}, Caption: "Афиша недели"},
	)
	var got []string
	for _, m := range content.Media {
		got = append(got, string(m.Kind)+":"+m.ID)
	}
	if !slices.Equal(got, []string{"image:big", "video:v1"}) || plain(content.Text) != "Афиша недели" || content.Ref != "https://t.me/channel/10" {
		t.Fatalf("media %v, text %q, ref %q", got, plain(content.Text), content.Ref)
	}
}

func TestUnsupportedContentIsLostAndLinked(t *testing.T) {
	poll := &models.Message{ID: 7, Chat: public, Poll: &models.Poll{Question: "Куда идём?"}}
	content := parse(t, channel, poll)
	if !content.Lost || content.Empty() || len(content.Link.Entities) != 1 || content.Link.Entities[0].URL != "https://t.me/channel/7" {
		t.Fatalf("got %+v", content)
	}
	poll.Chat.Username = ""
	if content := parse(t, channel, poll); len(content.Link.Units) != 0 || content.Ref != "«Канал» №7" {
		t.Fatalf("a link to a private channel would not open: %+v", content)
	}
}

func TestServiceMessageIsEmpty(t *testing.T) {
	if content := parse(t, channel, &models.Message{ID: 3, NewChatTitle: "Новое название"}); !content.Empty() {
		t.Fatalf("got %+v", content)
	}
}

func TestDisabledPreviewIsKept(t *testing.T) {
	disabled := true
	m := &models.Message{ID: 1, Text: "text"}
	if !parse(t, channel, m).Preview {
		t.Fatal("previews are shown by default")
	}
	m.LinkPreviewOptions = &models.LinkPreviewOptions{IsDisabled: &disabled}
	if parse(t, channel, m).Preview {
		t.Fatal("the disabled preview is lost")
	}
}

func TestRepostSaysWhereItCameFrom(t *testing.T) {
	for _, tc := range []struct{ origin, prefix, name, link string }{
		{`{"type":"channel","chat":{"id":-1,"title":"Источник","username":"source"},"message_id":5}`, "Переслано из ", "Источник", "https://t.me/source/5"},
		{`{"type":"channel","chat":{"id":-1,"title":"Источник"},"message_id":5}`, "Переслано из ", "Источник", ""},
		{`{"type":"chat","sender_chat":{"id":-1,"title":"Группа","username":"group"}}`, "Переслано из ", "Группа", "https://t.me/group"},
		{`{"type":"chat","sender_chat":{"id":-1,"title":"Группа"}}`, "Переслано из ", "Группа", ""},
		{`{"type":"user","sender_user":{"id":1,"first_name":"Имя","last_name":"Фамилия","username":"user"}}`, "Переслано от ", "Имя Фамилия", "https://t.me/user"},
		{`{"type":"user","sender_user":{"id":1,"first_name":"Имя"}}`, "Переслано от ", "Имя", ""},
		{`{"type":"hidden_user","sender_user_name":"Аноним"}`, "Переслано от ", "Аноним", ""},
		{`{"type":"hidden_user","sender_user_name":""}`, "", "", ""},
	} {
		payload := fmt.Sprintf(`{"message_id":8,"text":"Чужая новость","forward_origin":%s}`, tc.origin)
		content, ok, err := (&Client{}).Parse(channel, [][]byte{[]byte(payload)})
		if !ok || err != nil {
			t.Fatalf("%s: ok=%t, %v", tc.origin, ok, err)
		}
		text := "Чужая новость"
		var entities []post.Entity
		if tc.name != "" {
			text = tc.prefix + tc.name + "\n\n" + text
			entities = append(entities, post.Entity{Type: models.MessageEntityTypeItalic, Length: len([]rune(tc.prefix + tc.name))})
		}
		if tc.link != "" {
			entities = append(entities, post.Entity{
				Type: models.MessageEntityTypeTextLink, Offset: len([]rune(tc.prefix)), Length: len([]rune(tc.name)), URL: tc.link,
			})
		}
		if plain(content.Text) != text || !slices.Equal(content.Text.Entities, entities) {
			t.Errorf("%s: got %q, %+v", tc.origin, plain(content.Text), content.Text.Entities)
		}
	}
}

func TestParseKeepsWhatItUnderstands(t *testing.T) {
	c := &Client{}
	content, ok, err := c.Parse(channel, [][]byte{[]byte(`{"message_id":1,"message_thread_id":"unexpected","text":"keep this text"}`)})
	if !ok || err == nil || plain(content.Text) != "keep this text" {
		t.Fatalf("known fields were lost: ok=%t, %+v, %v", ok, content, err)
	}
	content, ok, err = c.Parse(channel, [][]byte{[]byte(`{"message_id":1,"text":"truncated"`), []byte(`{"message_id":2,"text":"valid"}`)})
	if !ok || err == nil || plain(content.Text) != "valid" {
		t.Fatalf("malformed JSON must be skipped without losing valid parts: ok=%t, %+v, %v", ok, content, err)
	}
	if _, ok, err = c.Parse(channel, [][]byte{[]byte(`{"message_id":`)}); ok || err == nil {
		t.Fatalf("nothing was understood: ok=%t, %v", ok, err)
	}
}

func TestGIFIsAnImageOnlyWhenItIsReallyAGIF(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    models.Animation
		want post.Kind
	}{
		{"GIF", models.Animation{FileID: "gif", FileName: "animation.gif", MimeType: "image/gif"}, post.Image},
		{"converted by Telegram", models.Animation{FileID: "mp4", FileName: "original.gif", MimeType: "video/mp4"}, post.Video},
	} {
		if m, ok := mediaOf(&models.Message{Animation: &tc.a}); !ok || m.Kind != tc.want {
			t.Fatalf("%s mapped to %+v", tc.name, m)
		}
	}
}

// files answers getFile with the path from the file id and serves its contents.
func files(t *testing.T, path string) *Client {
	t.Helper()

	return testClient(t, func(w http.ResponseWriter, method string, req *http.Request) {
		if method != "getFile" {
			fmt.Fprint(w, "bytes of ", method)

			return
		}
		fmt.Fprintf(w, `{"ok":true,"result":{"file_id":"id","file_path":%q}}`, path)
	})
}

func TestFetchDownloadsFromTheCloud(t *testing.T) {
	c := files(t, "photos/file_0.jpg")
	got, err := c.Fetch(t.Context(), post.Media{ID: "id", SourceID: "id", Name: "photo.jpg", Kind: post.Image}, 1<<20)
	if err != nil || string(got.Data) != "bytes of file_0.jpg" || got.Size != int64(len(got.Data)) || got.SourceID != "id" || got.Kind != post.Image {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestFetchTakesALocalFileFromDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "123:secret", "videos", "file_0.mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("video bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := files(t, path).Fetch(t.Context(), post.Media{ID: "id", Kind: post.Video, Size: 200 << 20}, 1<<40)
	if err != nil || got.Path != path || got.Data != nil || got.Size != 11 { // the real size, not the announced one
		t.Fatalf("got %+v, %v", got, err)
	}
	if err := got.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("downloaded file is still on the volume: %v", err)
	}
}

func TestMissingLocalFileErrorHidesThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "123:secret", "videos", "gone.mp4")
	_, err := files(t, path).Fetch(t.Context(), post.Media{ID: "id", Kind: post.Video}, 1<<40)
	if !post.IsFinal(err) || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "общем томе") {
		t.Fatalf("got %v", err)
	}
}

func TestFetchRefusesTooBigFilesBeforeDownloading(t *testing.T) {
	c := testClient(t, func(_ http.ResponseWriter, method string, _ *http.Request) { t.Errorf("unexpected %s", method) })
	c.downloadLimit = cloudDownloadLimit
	if _, err := c.Fetch(t.Context(), post.Media{Size: cloudDownloadLimit + 1}, 1<<40); !errors.Is(err, errTooBig) {
		t.Fatalf("got %v", err)
	}
	if _, err := c.Fetch(t.Context(), post.Media{Size: 11}, 10); !post.IsFinal(err) {
		t.Fatalf("got %v", err)
	}

	c = files(t, "photos/file_0.jpg")
	c.downloadLimit = 10
	if _, err := c.Fetch(t.Context(), post.Media{ID: "id", Size: 10}, 10); err != nil {
		t.Fatalf("a file at the limit: %v", err)
	}
}

func TestDownloadErrorHidesTheToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // no real server here: network waits would stop the fake clock
		sdk, err := bot.New("123:secret", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"file_id":"id","file_path":"photos/file_0.jpg"}}`))}, nil
			}),
		}))
		if err != nil {
			t.Fatal(err)
		}
		c := &Client{sdk: sdk, downloadLimit: 1 << 20, files: &http.Client{
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") }),
		}}
		_, err = c.Fetch(t.Context(), post.Media{ID: "id"}, 1<<20)
		if err == nil || post.IsFinal(err) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("got %v", err)
		}
	})
}
