package max

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/go-telegram/bot/models"
	"github.com/max-messenger/max-bot-api-client-go/v2/model"

	"github.com/smotim/perepost/internal/post"
)

type message struct {
	Recipient model.Recipient `json:"recipient"`
	Body      messageBody     `json:"body"`
	Link      *struct {
		Type    string      `json:"type"`
		Message messageBody `json:"message"`
	} `json:"link"`
	URL string `json:"url"`
}

type messageBody struct {
	Mid         string       `json:"mid"`
	Text        string       `json:"text"`
	Attachments []attachment `json:"attachments"`
	Markup      []markup     `json:"markup"`
}

type attachment struct {
	model.Attachment
	Payload struct {
		model.Payload
		FileName string `json:"filename"`
		Size     int64  `json:"size"`
	} `json:"payload"`
}

type markup struct {
	Type     string `json:"type"`
	From     int    `json:"from"`
	Length   int    `json:"length"`
	URL      string `json:"url"`
	UserLink string `json:"user_link"`
}

// Parse reads a message. An error with ok means that only a part of the
// fields was understood.
func (c *Client) Parse(channel post.Channel, payloads [][]byte) (post.Content, bool, error) {
	if len(payloads) == 0 {
		return post.Content{}, false, nil
	}
	var m message
	err := json.Unmarshal(payloads[0], &m)
	if err != nil {
		if _, partial := errors.AsType[*json.UnmarshalTypeError](err); !partial {
			return post.Content{}, false, err
		}
	}

	content := post.Content{Ref: m.URL, Text: m.Body.richText(), Preview: true}
	if webLink(m.URL) {
		content.Link = post.LinkText("Открыть пост в MAX", m.URL)
	} else {
		content.Ref = fmt.Sprintf("«%s», %s", channel.Title, m.Body.Mid)
	}
	addMedia(&content, m.Body.Attachments, m.Body.Mid, m.Body.Mid, 0)
	if m.Link != nil && m.Link.Type == "forward" {
		// A forwarded post can have no text or attachments of its own.
		content.Lost = true
		content.Text.Append(m.Link.Message.richText())
		addMedia(&content, m.Link.Message.Attachments, "", m.Body.Mid, len(m.Body.Attachments))
	}

	return content, true, err
}

// addMedia adds the downloadable attachments. owner is the message whose links
// can be refreshed; a forwarded one is not readable by its id.
func addMedia(content *post.Content, attachments []attachment, owner, mid string, offset int) {
	for i, a := range attachments {
		var kind post.Kind
		switch a.Type {
		case model.AttachShare:
			continue // Telegram builds previews from the links in the text
		case model.AttachImage:
			kind = post.Image
		case model.AttachVideo:
			kind = post.Video
		case model.AttachAudio:
			kind = post.Audio
		case model.AttachFile:
			kind = post.File
		default:
			content.Lost = true

			continue
		}
		content.Media = append(content.Media, post.Media{
			ID: a.Payload.Token, URL: a.Payload.URL, SourceID: fmt.Sprintf("%s:%d", mid, offset+i),
			Kind: kind, Name: cmp.Or(a.Payload.FileName, a.FileName), Size: cmp.Or(a.Payload.Size, int64(a.Size)), Owner: owner, Index: i,
		})
	}
}

var entityTypes = map[string]models.MessageEntityType{
	"strong":        models.MessageEntityTypeBold,
	"emphasized":    models.MessageEntityTypeItalic,
	"underline":     models.MessageEntityTypeUnderline,
	"strikethrough": models.MessageEntityTypeStrikethrough,
	"monospaced":    models.MessageEntityTypeCode,
	"quote":         models.MessageEntityTypeBlockquote,
	"link":          models.MessageEntityTypeTextLink,
	"heading":       models.MessageEntityTypeBold,
	"highlighted":   models.MessageEntityTypeUnderline,
	"user_mention":  models.MessageEntityTypeTextLink,
}

var validUsername = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

func (b messageBody) richText() post.RichText {
	text := post.NewRichText(b.Text, nil)
	for _, span := range b.Markup {
		if span.Type == "user_mention" {
			span.URL = ""
			username := strings.TrimPrefix(span.UserLink, "@")
			if validUsername.MatchString(username) {
				span.URL = "https://max.ru/" + username
			}
		}
		kind, ok := entityTypes[span.Type]
		if !ok || span.From < 0 || span.Length <= 0 || span.Length > len(text.Units)-span.From {
			continue
		}
		if kind == models.MessageEntityTypeTextLink && !webLink(span.URL) {
			continue
		}
		end := span.From + span.Length
		if post.LowSurrogate(text.Units[span.From]) || (end < len(text.Units) && post.LowSurrogate(text.Units[end])) {
			continue
		}
		text.Entities = append(text.Entities, post.Entity{Type: kind, Offset: span.From, Length: span.Length, URL: span.URL})
	}

	return text
}

func webLink(value string) bool {
	u, err := url.Parse(value)

	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
}

var (
	errMediaExpired = post.Final(errors.New("ссылка на вложение MAX недоступна"))
	errMediaSize    = post.Final(errors.New("вложение MAX превышает лимит пересылки"))
)

// Fetch downloads an attachment to a temporary file. An expired link is
// refreshed once from the message it belongs to.
func (c *Client) Fetch(ctx context.Context, m post.Media, limit int64) (post.Attached, error) {
	if limit <= 0 || m.Size > limit {
		return post.Attached{}, errMediaSize
	}
	attached, err := c.download(ctx, m, limit)
	if !errors.Is(err, errMediaExpired) || m.Owner == "" {
		return attached, err
	}
	fresh, readErr := c.read(ctx, m.Owner)
	if readErr != nil {
		slog.Warn("не удалось обновить ссылки на вложения MAX", "err", readErr)
		if !post.IsFinal(readErr) {
			return post.Attached{}, fmt.Errorf("не удалось обновить ссылку на вложение: %w", readErr)
		}
	}
	var content post.Content
	addMedia(&content, fresh.Body.Attachments, m.Owner, m.Owner, 0)
	for _, candidate := range content.Media {
		if candidate.Kind == m.Kind && ((m.ID != "" && candidate.ID == m.ID) || (m.ID == "" && candidate.Index == m.Index)) {
			m.URL, m.ID = candidate.URL, candidate.ID

			return c.download(ctx, m, limit)
		}
	}

	return attached, err
}

// read asks MAX for a message: its attachments come with new links.
func (c *Client) read(ctx context.Context, mid string) (message, error) {
	var m message
	err := post.Retry(ctx, func() error {
		err := c.get(ctx, "/messages/"+url.PathEscape(mid), &m)
		if _, partial := errors.AsType[*json.UnmarshalTypeError](err); partial {
			return nil // the other fields are filled, as in Parse
		}

		return err
	})

	return m, err
}

func (c *Client) download(ctx context.Context, m post.Media, limit int64) (post.Attached, error) {
	if m.Kind == post.Video && m.ID != "" {
		if address := c.videoURL(ctx, m.ID); address != "" {
			m.URL = address
		}
	}
	var attached post.Attached
	err := post.Retry(ctx, func() (err error) {
		attached, err = c.save(ctx, m, limit)

		return err
	})

	return attached, err
}

// videoURL returns the best quality. Without the details the video falls back
// to the URL from the message.
func (c *Client) videoURL(ctx context.Context, token string) string {
	var details model.VideoAttachmentDetails
	if err := post.Retry(ctx, func() (err error) {
		details, err = c.sdk.Messages.GetVideoAttachmentDetails(ctx, token)

		return post.WithoutURL(err)
	}); err != nil {
		slog.Warn("не удалось получить ссылки на видео MAX", "err", err)
	}
	if u := details.Urls; u != nil {
		for _, mp4 := range []*string{u.Mp41080, u.Mp4720, u.Mp4480, u.Mp4360, u.Mp4240, u.Mp4144} {
			if mp4 != nil && *mp4 != "" {
				return *mp4
			}
		}
	}

	return ""
}

func (c *Client) save(ctx context.Context, m post.Media, limit int64) (post.Attached, error) {
	if !strings.HasPrefix(m.URL, "https://") || !webLink(m.URL) {
		return post.Attached{}, errMediaExpired
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.URL, nil)
	if err != nil {
		return post.Attached{}, errMediaExpired
	}
	resp, err := c.media.Do(req)
	if err != nil {
		return post.Attached{}, post.WithoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if post.Refused(resp.StatusCode) && resp.StatusCode != http.StatusTooManyRequests {
			return post.Attached{}, errMediaExpired
		}

		return post.Attached{}, fmt.Errorf("скачивание MAX: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return post.Attached{}, errMediaSize
	}
	file, err := os.CreateTemp(c.mediaDir, "download-")
	if err != nil {
		return post.Attached{}, post.WithoutPath(err)
	}
	size, err := io.Copy(file, io.LimitReader(resp.Body, limit+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || size > limit {
		_ = os.Remove(file.Name())
		if size > limit {
			return post.Attached{}, errMediaSize
		}

		return post.Attached{}, post.WithoutPath(errors.Join(err, closeErr))
	}

	return post.Attached{Kind: m.Kind, Path: file.Name(), Name: fileName(m, resp.Header), SourceID: m.SourceID, Size: size}, nil
}

// fileName is the name from the post, from the server or a generic one.
func fileName(m post.Media, header http.Header) string {
	_, disposition, _ := mime.ParseMediaType(header.Get("Content-Disposition"))
	m.Name = cmp.Or(cleanName(m.Name), cleanName(disposition["filename"]))

	return m.FileName()
}

// cleanName leaves the last component of a name without control characters,
// or nothing when there is no name in it.
func cleanName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return -1
		case r == '\\':
			return '/'
		}

		return r
	}, name)
	if name = path.Base(name); name == "." || name == ".." || name == "/" {
		return ""
	}

	return name
}
