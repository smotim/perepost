package telegram

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

var (
	// errNotOnVolume means the local server's file is not where it said: the
	// volume is not shared with perepost.
	errNotOnVolume = post.Final(errors.New("файл от сервера Bot API не найден на общем томе — у perepost и telegram-bot-api должен быть один том по одному пути"))
	errTooBig      = post.Final(errors.New("файл больше 20 МБ: облачный Bot API такие не отдаёт — поможет свой сервер Bot API (TELEGRAM_API_URL, см. README)"))
)

// Parse reads a message or all parts of an album. An error with ok means that
// only a part of the fields was understood.
func (c *Client) Parse(channel post.Channel, payloads [][]byte) (post.Content, bool, error) {
	msgs, err := messages(payloads)
	if len(msgs) == 0 {
		return post.Content{}, false, err
	}
	slices.SortFunc(msgs, func(a, b *models.Message) int { return a.ID - b.ID })

	content := post.Content{Ref: fmt.Sprintf("«%s» №%d", channel.Title, msgs[0].ID), Preview: true}
	// The name comes with every post, so a renamed channel keeps its links.
	if name := msgs[0].Chat.Username; name != "" { // a private channel's link would not open for readers
		content.Ref = fmt.Sprintf("https://t.me/%s/%d", name, msgs[0].ID)
		content.Link = post.LinkText("Открыть пост в Telegram", content.Ref)
	}
	if from, ok := forwardedFrom(msgs[0]); ok {
		content.Text.Append(from)
	}
	for _, m := range msgs {
		if m.Text != "" {
			content.Text.Append(post.NewRichText(m.Text, m.Entities))
		} else {
			content.Text.Append(post.NewRichText(m.Caption, m.CaptionEntities))
		}
		if o := m.LinkPreviewOptions; o != nil && o.IsDisabled != nil && *o.IsDisabled {
			content.Preview = false
		}
		if media, ok := mediaOf(m); ok {
			content.Media = append(content.Media, media)
		} else if unsupported(m) {
			content.Lost = true
		}
	}

	return content, true, err
}

func messages(payloads [][]byte) ([]*models.Message, error) {
	var msgs []*models.Message
	var problems []error
	for _, payload := range payloads {
		var m models.Message
		if err := json.Unmarshal(payload, &m); err != nil {
			problems = append(problems, err)
			if _, partial := errors.AsType[*json.UnmarshalTypeError](err); !partial {
				continue
			}
		}
		msgs = append(msgs, &m)
	}

	return msgs, errors.Join(problems...)
}

func mediaOf(m *models.Message) (post.Media, bool) {
	image := func(sizes []models.PhotoSize) post.Media {
		p := sizes[len(sizes)-1] // the largest size

		return post.Media{ID: p.FileID, Size: int64(p.FileSize), Name: "photo.jpg", Kind: post.Image, Width: p.Width, Height: p.Height}
	}
	media := func(kind post.Kind, fileID string, size int64, name string) post.Media {
		return post.Media{ID: fileID, Size: size, Name: name, Kind: kind}
	}

	var md post.Media
	switch {
	case len(m.Photo) > 0:
		md = image(m.Photo)
	case m.LivePhoto != nil && len(m.LivePhoto.Photo) > 0:
		md = image(m.LivePhoto.Photo)
	case m.Video != nil:
		md = media(post.Video, m.Video.FileID, m.Video.FileSize, cmp.Or(m.Video.FileName, "video.mp4"))
	// Before Document: Telegram fills both fields for a GIF
	case m.Animation != nil:
		a := m.Animation
		md = media(post.Video, a.FileID, a.FileSize, cmp.Or(a.FileName, "animation.mp4"))
		md.Width, md.Height = a.Width, a.Height
		if a.MimeType == "image/gif" || (a.MimeType == "" && strings.EqualFold(filepath.Ext(a.FileName), ".gif")) {
			md.Kind, md.Name = post.Image, cmp.Or(a.FileName, "animation.gif")
		}
	case m.VideoNote != nil:
		md = media(post.Video, m.VideoNote.FileID, int64(m.VideoNote.FileSize), "video_note.mp4")
	case m.Voice != nil:
		md = media(post.Audio, m.Voice.FileID, m.Voice.FileSize, "voice.ogg")
		md.Duration = m.Voice.Duration
	case m.Audio != nil:
		md = media(post.File, m.Audio.FileID, m.Audio.FileSize, cmp.Or(m.Audio.FileName, "audio.mp3"))
	case m.Document != nil:
		md = media(post.File, m.Document.FileID, m.Document.FileSize, cmp.Or(m.Document.FileName, "file"))
	default:
		return post.Media{}, false
	}
	md.SourceID = md.ID // the payload is saved, so the id is the same on every attempt

	return md, true
}

// unsupported is content not mirrored by perepost. Some types exist on MAX
// too, but need a separate conversion. Stickers and service messages are skipped.
func unsupported(m *models.Message) bool {
	return m.Poll != nil || m.Location != nil || m.Contact != nil || m.PaidMedia != nil ||
		m.Story != nil || m.Game != nil || m.Checklist != nil || m.Giveaway != nil ||
		m.Invoice != nil || m.RichMessage != nil
}

// forwardedFrom is the "Переслано из …" line of a repost: without it someone
// else's post would look like the channel's own.
func forwardedFrom(m *models.Message) (post.RichText, bool) {
	o := m.ForwardOrigin
	if o == nil {
		return post.RichText{}, false
	}

	var prefix, name, link string
	switch {
	case o.MessageOriginChannel != nil:
		c := o.MessageOriginChannel
		prefix, name = "Переслано из ", c.Chat.Title
		if c.Chat.Username != "" {
			link = fmt.Sprintf("https://t.me/%s/%d", c.Chat.Username, c.MessageID)
		}
	case o.MessageOriginChat != nil:
		c := o.MessageOriginChat.SenderChat
		prefix, name = "Переслано из ", c.Title
		if c.Username != "" {
			link = "https://t.me/" + c.Username
		}
	case o.MessageOriginUser != nil:
		u := o.MessageOriginUser.SenderUser
		prefix, name = "Переслано от ", strings.TrimSpace(u.FirstName+" "+u.LastName)
		if u.Username != "" {
			link = "https://t.me/" + u.Username
		}
	case o.MessageOriginHiddenUser != nil:
		prefix, name = "Переслано от ", o.MessageOriginHiddenUser.SenderUserName
	}
	if name == "" {
		return post.RichText{}, false
	}

	t := post.NewRichText(prefix+name, nil)
	t.Entities = append(t.Entities, post.Entity{Type: models.MessageEntityTypeItalic, Length: len(t.Units)})
	if link != "" {
		offset := len(utf16.Encode([]rune(prefix)))
		t.Entities = append(t.Entities, post.Entity{
			Type: models.MessageEntityTypeTextLink, Offset: offset, Length: len(t.Units) - offset, URL: link,
		})
	}

	return t, true
}

// Fetch downloads a file. A local Bot API server has already put it on the
// shared volume and answers with an absolute path; the cloud one is downloaded
// whole, because MAX needs the size up front. The path contains the bot token,
// so it never goes into errors or logs.
func (c *Client) Fetch(ctx context.Context, m post.Media, limit int64) (post.Attached, error) {
	if m.Size > c.downloadLimit {
		return post.Attached{}, errTooBig
	}
	if m.Size > limit {
		return post.Attached{}, post.Final(errors.New("вложение превышает лимит пересылки"))
	}
	attached := post.Attached{Kind: m.Kind, Name: m.Name, SourceID: m.SourceID, Width: m.Width, Height: m.Height, Duration: m.Duration}
	err := post.Retry(ctx, func() error { return c.download(ctx, m.ID, &attached) })

	return attached, err
}

func (c *Client) download(ctx context.Context, fileID string, to *post.Attached) error {
	file, err := c.sdk.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return classify(err)
	}
	if filepath.IsAbs(file.FilePath) {
		info, err := os.Stat(file.FilePath)
		if err != nil {
			return fmt.Errorf("%w (%w)", errNotOnVolume, post.WithoutPath(err))
		}
		to.Path, to.Size = file.FilePath, info.Size()

		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.sdk.FileDownloadLink(file), nil)
	if err != nil {
		return post.Final(errors.New("не удалось собрать запрос на скачивание"))
	}
	resp, err := c.files.Do(req)
	if err != nil {
		return fmt.Errorf("скачивание файла: %w", post.WithoutURL(err)) // the URL contains the bot token
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("скачивание файла: Telegram ответил %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, cloudDownloadLimit+1))
	if err != nil {
		return fmt.Errorf("скачивание файла: %w", err)
	}
	if len(data) > cloudDownloadLimit {
		return errTooBig
	}
	to.Data, to.Size = data, int64(len(data))

	return nil
}
