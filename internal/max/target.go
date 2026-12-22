package max

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	maxbot "github.com/max-messenger/max-bot-api-client-go/v2"
	"github.com/max-messenger/max-bot-api-client-go/v2/model"

	"github.com/smotim/perepost/internal/post"
)

// Limits: MAX limits depend on the kind of a file, see Accept.
func (c *Client) Limits() (file, total int64) { return math.MaxInt64, math.MaxInt64 }

// HoldsFiles: MAX takes files before the message, one at a time.
func (c *Client) HoldsFiles() bool { return false }

var errMediaInvalid = post.Final(errors.New("вложение не соответствует ограничениям MAX"))

// Accept checks the limits by what is known before the download.
func (c *Client) Accept(m post.Media) error {
	return validate(m.Kind, m.Size, m.Width, m.Height, m.Duration)
}

func validate(kind post.Kind, size int64, width, height, duration int) error {
	limit := int64(4_000_000_000)
	switch kind {
	case post.Image:
		limit = 50_000_000
		if width > 7680 || height > 7680 {
			return fmt.Errorf("%w: изображение больше 7680 × 7680", errMediaInvalid)
		}
	case post.Video:
		limit = 250_000_000
	case post.Audio:
		limit = 256_000_000
		if duration > 3600 {
			return fmt.Errorf("%w: аудио длиннее 60 минут", errMediaInvalid)
		}
	}
	if size > limit {
		return fmt.Errorf("%w: %s больше %d МБ", errMediaInvalid, kind, limit/1_000_000)
	}

	return nil
}

// inspect corrects the kind by the contents: Telegram can return GIF bytes
// even when the name ends in .mp4.
func inspect(f post.Attached) (post.Attached, error) {
	if f.Kind.Visual() {
		r, err := f.Open()
		if err != nil {
			return f, err
		}
		var head [512]byte
		n, readErr := io.ReadFull(r, head[:])
		_ = r.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return f, readErr
		}
		if n >= 6 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a") {
			f.Kind = post.Image
			f.Name = strings.TrimSuffix(f.Name, filepath.Ext(f.Name)) + ".gif"
		} else if http.DetectContentType(head[:n]) == "video/mp4" && f.Kind == post.Image {
			f.Kind = post.Video
			f.Name = strings.TrimSuffix(f.Name, filepath.Ext(f.Name)) + ".mp4"
		}
	}
	if f.Kind == post.Image {
		r, err := f.Open()
		if err != nil {
			return f, err
		}
		cfg, _, decodeErr := image.DecodeConfig(r)
		_ = r.Close()
		if decodeErr == nil {
			f.Width, f.Height = cfg.Width, cfg.Height
		}
	}

	return f, validate(f.Kind, f.Size, f.Width, f.Height, f.Duration)
}

// Upload sends a file to MAX and returns the token to publish it with.
func (c *Client) Upload(ctx context.Context, f post.Attached) (post.Upload, error) {
	f, err := inspect(f)
	if err != nil {
		return post.Upload{}, err
	}
	upload := post.Upload{Kind: f.Kind, SourceID: f.SourceID}
	err = post.Retry(ctx, func() error {
		r, err := f.Open()
		if err != nil {
			return err
		}
		defer func() { _ = r.Close() }()
		upload.Token, err = c.uploads.Upload(ctx, model.UploadType(f.Kind), r, f.Name, f.Size)

		return post.WithoutURL(err) // the upload URL is signed
	})

	return upload, err
}

// Compose lays a post out as messages: photos and videos with the start of the
// text first, then the rest of the text, then the files, which MAX allows only
// one per message. MAX channels notify subscribers for every part.
func (c *Client) Compose(text post.RichText, uploads []post.Upload, preview bool) []post.Message {
	var first, files []post.Upload
	for _, u := range uploads {
		if u.Kind.Visual() {
			first = append(first, u)
		} else {
			files = append(files, u)
		}
	}
	if len(first) == 0 && len(files) > 0 {
		first, files = files[:1], files[1:]
	}
	parts := richText(text).split(textLimit)
	var messages []post.Message
	if len(first) > 0 {
		m := post.Message{Media: first, Preview: preview, Copies: []post.CopyKind{post.CopyCaption}}
		if len(parts) > 0 {
			m.Text, parts = parts[0], parts[1:]
		}
		messages = append(messages, m)
	}
	messages = append(messages, texts(parts, preview)...)
	for _, f := range files {
		messages = append(messages, post.Message{Media: []post.Upload{f}, Preview: preview, Copies: []post.CopyKind{post.CopyMedia}})
	}

	return messages
}

// Revise lays out an edited text over an existing copy.
func (c *Client) Revise(text post.RichText, captioned, preview bool) (post.Message, []post.Message) {
	var caption post.Message
	parts := richText(text).split(textLimit)
	if captioned && len(parts) > 0 {
		caption.Text, parts = parts[0], parts[1:]
	}

	return caption, texts(parts, preview)
}

func texts(parts []string, preview bool) []post.Message {
	messages := make([]post.Message, len(parts))
	for i, part := range parts {
		messages[i] = post.Message{Text: part, Preview: preview, Copies: []post.CopyKind{post.CopyText}}
	}

	return messages
}

// Send publishes one message and returns its id.
func (c *Client) Send(ctx context.Context, channel post.Key, m post.Message) ([]string, error) {
	return post.RetryPublish(ctx, func() ([]string, error) { return c.sendOnce(ctx, channel.ID, m) })
}

// sendOnce makes one HTTP request, so that only confirmed rejections are
// repeated: the SDK repeats its POST even after a lost response.
func (c *Client) sendOnce(ctx context.Context, chatID int64, m post.Message) ([]string, error) {
	ctx = post.PaceFor(ctx, strconv.FormatInt(chatID, 10))
	body := model.NewMessageBody{Text: m.Text, Attachments: make([]model.Attachment, 0, len(m.Media))}
	if m.Text != "" {
		body.Format = model.FormatHTML
	}
	for _, a := range m.Media {
		body.Attachments = append(body.Attachments, model.Attachment{Type: model.AttachmentType(a.Kind), Payload: model.Payload{Token: a.Token}})
	}
	// MAX channels require notifications: notify=false rejects the message.
	// Leave notify unset to use the platform default for every part.
	query := url.Values{"chat_id": {strconv.FormatInt(chatID, 10)}}
	if !m.Preview {
		query.Set("disable_link_preview", "true")
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, &post.Rejection{Message: err.Error(), Cause: err}
	}
	resp, err := c.request(ctx, http.MethodPost, query, payload)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, failed(resp)
	}
	var result model.SendMessageResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("ответ публикации MAX: %w", err)
	}
	if result.Message.Body.Mid == "" {
		return nil, errors.New("MAX не вернул mid")
	}

	return []string{result.Message.Body.Mid}, nil
}

func (c *Client) request(ctx context.Context, method string, query url.Values, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/messages?"+query.Encode(), bytes.NewReader(payload))
	if err != nil {
		return nil, &post.Rejection{Message: "не удалось собрать запрос к MAX"}
	}
	req.Header.Set(maxbot.AuthorizationHeader, c.token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.publish.Do(req)
	if err != nil {
		return nil, post.WithoutURL(err)
	}

	return resp, nil
}

// Edit replaces the text of a copy. Without the attachments field MAX keeps them.
func (c *Client) Edit(ctx context.Context, channel post.Key, target post.Copy, m post.Message) error {
	payload, err := json.Marshal(struct {
		Text   string           `json:"text"`
		Format model.TextFormat `json:"format"`
	}{m.Text, model.FormatHTML})
	if err != nil {
		return post.Final(err)
	}

	return post.Retry(ctx, func() error { return c.mutate(ctx, http.MethodPut, channel.ID, target.ID, payload) })
}

// Delete removes a copy.
func (c *Client) Delete(ctx context.Context, channel post.Key, target post.Copy) error {
	return post.Retry(ctx, func() error { return c.mutate(ctx, http.MethodDelete, channel.ID, target.ID, nil) })
}

func (c *Client) mutate(ctx context.Context, method string, chatID int64, mid string, payload []byte) error {
	ctx = post.PaceFor(ctx, strconv.FormatInt(chatID, 10))
	resp, err := c.request(ctx, method, url.Values{"message_id": {mid}}, payload)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if method == http.MethodDelete && resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 300 {
		return failed(resp)
	}
	var result struct {
		model.SimpleQueryResult
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&result); err != nil {
		return err
	}
	if result.Success {
		return nil
	}

	rejection := &post.Rejection{Message: describe("MAX не подтвердил изменение", result.Code, result.Message)}
	missing := result.Code == "not.found"
	if method == http.MethodPut && result.Message == "Error on message edit" && (result.Code == "proto.payload" || result.Code == "") {
		// MAX can return this generic edit error for a deleted message.
		// Only skip the edit if reading the same message confirms it is missing.
		lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, lookupErr := c.sdk.Messages.GetMessageByID(lookupCtx, mid)
		failure, ok := errors.AsType[*maxbot.Error](lookupErr)
		missing = ok && failure.Code == "not.found"
		if lookupErr != nil && !missing {
			return fmt.Errorf("%w (проверка копии MAX: %w)", rejection, post.WithoutURL(lookupErr))
		}
	}
	if !missing {
		return rejection
	}
	if method == http.MethodDelete {
		return nil
	}
	slog.Info("копия MAX отсутствует, правка пропущена", "chat_id", chatID, "message_id", mid)

	return fmt.Errorf("%w: %w", post.ErrCopyMissing, rejection)
}
