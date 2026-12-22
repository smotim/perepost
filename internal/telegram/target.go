package telegram

import (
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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/smotim/perepost/internal/post"
)

const (
	textLimit    = 4096
	captionLimit = 1024
	albumLimit   = 10
	photoLimit   = 10 << 20
)

// Limits returns the largest file and the largest total of one post.
func (c *Client) Limits() (file, total int64) { return c.uploadLimit, c.postLimit }

// HoldsFiles: a file goes inside the message, so it has to stay until then.
func (c *Client) HoldsFiles() bool { return true }

// Accept rules out nothing before the download: unsupported media is sent as a document.
func (c *Client) Accept(post.Media) error { return nil }

// Upload keeps the file for Send. Media Telegram would refuse stays intact as
// a document instead of failing a whole album. The downloaded bytes decide:
// filenames and Content-Type can lie.
func (c *Client) Upload(_ context.Context, f post.Attached) (post.Upload, error) {
	kind, err := kindFor(f)

	return post.Upload{Kind: kind, SourceID: f.SourceID, File: f}, err
}

func kindFor(f post.Attached) (post.Kind, error) {
	if !f.Kind.Visual() {
		return f.Kind, nil
	}
	file, err := f.Open()
	if err != nil {
		return f.Kind, err
	}
	defer func() { _ = file.Close() }()
	usable := false
	if f.Kind == post.Image {
		cfg, format, err := image.DecodeConfig(file)
		usable = err == nil && (format == "jpeg" || format == "png") && f.Size <= photoLimit && photoFits(cfg.Width, cfg.Height)
	} else {
		var header [512]byte
		n, _ := io.ReadFull(file, header[:])
		usable = http.DetectContentType(header[:n]) == "video/mp4"
	}
	if !usable {
		return post.File, nil
	}

	return f.Kind, nil
}

func photoFits(width, height int) bool {
	return width > 0 && height > 0 && width+height <= 10000 && width <= 20*height && height <= 20*width
}

// Compose lays a post out as messages: albums of photos and videos, files one
// by one, then the text that did not fit into the first caption. Everything
// after the first message is silent.
func (c *Client) Compose(text post.RichText, uploads []post.Upload, _ bool) []post.Message {
	var messages []post.Message
	from := 0
	for len(uploads) > 0 {
		n := 1
		if uploads[0].Kind.Visual() {
			for n < min(albumLimit, len(uploads)) && uploads[n].Kind.Visual() {
				n++
			}
		}
		m := post.Message{Media: uploads[:n], Quiet: len(messages) > 0, Copies: slices.Repeat([]post.CopyKind{post.CopyMedia}, n)}
		if !m.Quiet {
			m.Text, m.Entities, from = part(text, from, captionLimit)
			m.Copies[0] = post.CopyCaption
		}
		messages = append(messages, m)
		uploads = uploads[n:]
	}

	return append(messages, texts(text, from, len(messages) > 0)...)
}

// Revise lays out an edited text over an existing copy.
func (c *Client) Revise(text post.RichText, captioned, _ bool) (post.Message, []post.Message) {
	var caption post.Message
	from := 0
	if captioned {
		caption.Text, caption.Entities, from = part(text, from, captionLimit)
	}

	return caption, texts(text, from, true)
}

func texts(text post.RichText, from int, quiet bool) []post.Message {
	var messages []post.Message
	for from < len(text.Units) {
		m := post.Message{Quiet: quiet || len(messages) > 0, Copies: []post.CopyKind{post.CopyText}}
		m.Text, m.Entities, from = part(text, from, textLimit)
		if m.Text != "" {
			messages = append(messages, m)
		}
	}

	return messages
}

// part cuts at most limit units starting at from, preferably at a line break
// or a space, and returns where the next part starts.
func part(t post.RichText, from, limit int) (string, []post.Entity, int) {
	from = post.SkipSpace(t.Units, from)
	end := post.TrimRight(t.Units, len(t.Units))
	if from >= end {
		return "", nil, len(t.Units)
	}
	to := min(from+limit, end)
	if to < end {
		start := from + limit/2
		for _, sep := range []uint16{'\n', ' '} {
			for at, unit := range slices.Backward(t.Units[start:to]) {
				if unit == sep {
					to = start + at

					break
				}
			}
			if to < from+limit {
				break
			}
		}
		if post.LowSurrogate(t.Units[to]) {
			to--
		}
	}
	next := to
	to = post.TrimRight(t.Units, to)
	var entities []post.Entity
	for _, e := range t.Entities {
		left, right := max(e.Offset, from), min(e.Offset+e.Length, to)
		if left < right {
			e.Offset, e.Length = left-from, right-left
			entities = append(entities, e)
		}
	}

	return string(utf16.Decode(t.Units[from:to])), entities, next
}

// Send publishes one message and returns the ids of what it became.
func (c *Client) Send(ctx context.Context, channel post.Key, m post.Message) ([]string, error) {
	params := map[string]any{"chat_id": channel.ID, "disable_notification": m.Quiet}
	method := "sendMessage"
	formatted := params
	entityKey := "entities"
	switch len(m.Media) {
	case 0:
		params["text"] = m.Text
	case 1:
		field := "document"
		switch m.Media[0].Kind {
		case post.Image:
			field = "photo"
		case post.Video:
			field = "video"
			params["supports_streaming"] = true
		}
		method = "send" + strings.ToUpper(field[:1]) + field[1:]
		params[field] = "attach://" + fileField(0)
		params["caption"] = m.Text
		entityKey = "caption_entities"
	default:
		method = "sendMediaGroup"
		album := make([]map[string]any, 0, len(m.Media))
		for i, media := range m.Media {
			item := map[string]any{"type": "photo", "media": "attach://" + fileField(i)}
			if media.Kind == post.Video {
				item["type"] = "video"
				item["supports_streaming"] = true
			}
			album = append(album, item)
		}
		album[0]["caption"] = m.Text
		params["media"] = album
		formatted = album[0]
		entityKey = "caption_entities"
	}
	if len(m.Entities) > 0 {
		formatted[entityKey] = m.Entities
	}

	return post.RetryPublish(ctx, func() ([]string, error) {
		type sent struct {
			ID int `json:"message_id"`
		}
		var messages []sent
		var err error
		if method == "sendMediaGroup" {
			err = c.call(ctx, method, params, m.Media, &messages)
		} else {
			messages = make([]sent, 1)
			err = c.call(ctx, method, params, m.Media, &messages[0])
		}
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(messages))
		missing := len(messages) != max(1, len(m.Media))
		for i, message := range messages {
			if message.ID == 0 {
				missing = true

				continue
			}
			ids[i] = strconv.Itoa(message.ID)
		}
		if missing {
			return ids, errors.New("неполный список id в ответе Telegram")
		}

		return ids, nil
	})
}

// Edit replaces the text or the caption of a copy.
func (c *Client) Edit(ctx context.Context, channel post.Key, target post.Copy, m post.Message) error {
	method, textKey, entityKey := "editMessageText", "text", "entities"
	if target.Kind == post.CopyCaption {
		method, textKey, entityKey = "editMessageCaption", "caption", "caption_entities"
	}
	mid, err := strconv.Atoi(target.ID)
	if err != nil {
		return post.Final(err)
	}

	return post.Retry(ctx, func() error {
		var result json.RawMessage
		params := map[string]any{"chat_id": channel.ID, "message_id": mid, textKey: m.Text}
		if len(m.Entities) > 0 {
			params[entityKey] = m.Entities
		}
		err := c.call(ctx, method, params, nil, &result)
		if rejectedWith(err, "message is not modified") {
			return nil
		}
		if rejectedWith(err, "message to edit not found") {
			slog.Info("копия Telegram отсутствует, правка пропущена", "chat_id", channel.ID, "message_id", mid)

			return fmt.Errorf("%w: %w", post.ErrCopyMissing, err)
		}

		return err
	})
}

// Delete removes a copy.
func (c *Client) Delete(ctx context.Context, channel post.Key, target post.Copy) error {
	mid, err := strconv.Atoi(target.ID)
	if err != nil {
		return post.Final(err)
	}
	var tombstone bool
	err = post.Retry(ctx, func() error {
		var result bool
		err := c.call(ctx, "deleteMessage", map[string]any{"chat_id": channel.ID, "message_id": mid}, nil, &result)
		if rejectedWith(err, "message to delete not found") {
			return nil
		}
		if rejectedWith(err, "message can't be deleted") {
			tombstone = true

			return nil
		}
		if err == nil && !result {
			return &post.Rejection{Message: "Telegram не подтвердил удаление"}
		}

		return err
	})
	if err != nil || !tombstone {
		return err
	}
	// Telegram cannot remove copies older than 48 hours. Its own channel posts
	// can still be edited; remove their stale contents.
	if target.Kind == post.CopyMedia {
		target.Kind = post.CopyCaption
	}
	if err := c.Edit(ctx, channel, target, post.Message{Text: "Содержимое удалено."}); !errors.Is(err, post.ErrCopyMissing) {
		return err
	}

	return nil
}
