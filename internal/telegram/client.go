// Package telegram is the Telegram side of the relay: it receives channel
// posts, downloads their files and publishes posts of the other platform.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
)

const cloudURL = "https://api.telegram.org"

// cloudDownloadLimit is the largest file the cloud Bot API lets a bot download.
// A local Bot API server (--local mode) has no such limit.
const cloudDownloadLimit = 20 << 20

type Options struct {
	// LocalURL is an own Bot API server: files up to 2 GB instead of 20 MB.
	LocalURL string
	// Pace is the least time between two requests to one channel.
	Pace time.Duration
}

// Client works with the Bot API. The SDK covers simple calls; publishing and
// polling go through call, because the SDK confirms a polled update once a
// handler takes it, not once the post is saved to the queue, and its uploads
// buffer the entire multipart body.
type Client struct {
	sdk           *bot.Bot
	baseURL       string
	token         string
	http          *http.Client // API calls, paced
	files         *http.Client // downloads
	downloadLimit int64        // largest file Telegram hands out
	uploadLimit   int64        // largest file Telegram accepts
	postLimit     int64        // largest total of one post kept on disk
}

// callTimeout bounds a request without files: those are given the time of the
// client, because a post can carry up to 2 GB.
const callTimeout = 90 * time.Second

func New(token string, o Options) (*Client, error) {
	transport := post.Transport()
	paced := post.PacedTransport(transport, o.Pace)
	c := &Client{
		baseURL: cloudURL, token: token,
		http:          &http.Client{Transport: paced, Timeout: 15 * time.Minute, CheckRedirect: noRedirect},
		files:         &http.Client{Transport: transport, Timeout: 5 * time.Minute},
		downloadLimit: cloudDownloadLimit, uploadLimit: 50 << 20, postLimit: 200 << 20,
	}
	options := []bot.Option{bot.WithHTTPClient(time.Minute, &http.Client{Transport: paced, Timeout: time.Minute})}
	if o.LocalURL != "" {
		options = append(options, bot.WithServerURL(o.LocalURL))
		c.baseURL = o.LocalURL
		c.downloadLimit, c.uploadLimit, c.postLimit = math.MaxInt64, 2_000_000_000, 2_000_000_000
	}
	sdk, err := bot.New(token, options...)
	if err != nil {
		// The SDK hides the token in the address, but not one with a stray character.
		return nil, fmt.Errorf("не удалось подключиться к Telegram: %w", post.WithoutURL(err))
	}
	c.sdk = sdk

	return c, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Notify writes a plain message to a user.
func (c *Client) Notify(ctx context.Context, userID int64, text string) error {
	ctx = post.PaceFor(ctx, strconv.FormatInt(userID, 10))
	_, err := c.sdk.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: userID, Text: text, LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: bot.True()},
	})

	return err
}

// Resolve finds a channel by link, @name or numeric id.
func (c *Client) Resolve(ctx context.Context, ref string) (post.Channel, error) {
	var chatID any = "@" + post.ChannelName(ref, "t.me")
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		chatID = id
	}
	chat, err := c.sdk.GetChat(ctx, &bot.GetChatParams{ChatID: chatID})
	if err = classify(err); err != nil {
		if !post.IsFinal(err) {
			return post.Channel{}, fmt.Errorf("не удалось проверить канал Telegram %q: %w", ref, err)
		}

		return post.Channel{}, fmt.Errorf("канал Telegram %q не найден, у закрытого канала укажите числовой id (%w)", ref, err)
	}
	if chat.Type != models.ChatTypeChannel {
		return post.Channel{}, fmt.Errorf("чат Telegram %q: %w", ref, post.ErrNotChannel)
	}

	return post.Channel{Key: post.Key{Platform: post.Telegram, ID: chat.ID}, Title: chat.Title}, nil
}

// CheckSource checks that the bot is an administrator of the channel:
// Telegram sends channel posts to administrators only. A bot removed from the
// admins gets no error — posts just stop coming.
func (c *Client) CheckSource(ctx context.Context, channel post.Channel) error {
	member, err := c.sdk.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: channel.ID, UserID: c.sdk.ID()})
	if err != nil {
		return fmt.Errorf("не удалось проверить права бота в канале Telegram «%s»: %w", channel.Title, classify(err))
	}
	if member.Type != models.ChatMemberTypeAdministrator {
		return post.Final(fmt.Errorf("бот не администратор канала Telegram «%s»: посты канала Telegram присылает только администраторам", channel.Title))
	}

	return nil
}

// Check checks that the bot can publish to the channel.
func (c *Client) Check(ctx context.Context, channel post.Channel) error {
	member, err := c.sdk.GetChatMember(ctx, &bot.GetChatMemberParams{ChatID: channel.ID, UserID: c.sdk.ID()})
	if err != nil {
		return fmt.Errorf("не удалось проверить право публикации в Telegram «%s»: %w", channel.Title, classify(err))
	}
	if member.Administrator == nil || !member.Administrator.CanPostMessages {
		return post.Final(fmt.Errorf("боту нужно право публикации в канале Telegram «%s»", channel.Title))
	}

	return nil
}

// classify marks SDK errors that another attempt will not fix and those that
// tell when to try again. A revoked token is not among them: it says nothing
// about the post at hand.
func classify(err error) error {
	if limited, ok := errors.AsType[*bot.TooManyRequestsError](err); ok {
		return &post.Rejection{Message: err.Error(), Delay: post.RateLimitDelay(strconv.Itoa(limited.RetryAfter)), Cause: err}
	}
	if errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorForbidden) || errors.Is(err, bot.ErrorNotFound) {
		return post.Final(err)
	}

	return err
}

func (c *Client) call(ctx context.Context, method string, payload any, files []post.Upload, result any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return &post.Rejection{Message: err.Error(), Cause: err}
	}
	if method != "getUpdates" {
		var destination struct {
			ChatID json.RawMessage `json:"chat_id"`
		}
		if err := json.Unmarshal(data, &destination); err != nil {
			return &post.Rejection{Message: err.Error(), Cause: err}
		}
		ctx = post.PaceFor(ctx, string(destination.ChatID))
	}
	var body io.Reader = bytes.NewReader(data)
	contentType, length := "application/json", int64(len(data))
	if len(files) > 0 {
		form, err := newMultipart(data, files)
		if err != nil {
			return &post.Rejection{Message: err.Error(), Cause: err}
		}
		defer form.close()
		body, contentType, length = form.body, form.contentType, form.length
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, body)
	if err != nil {
		return &post.Rejection{Message: "не удалось собрать запрос к Telegram"}
	}
	req.Header.Set("Content-Type", contentType)
	req.ContentLength = length
	resp, err := c.http.Do(req)
	if err != nil {
		return post.WithoutURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reply struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		ErrorCode   int             `json:"error_code"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&reply); err != nil {
		if !post.Refused(resp.StatusCode) {
			return fmt.Errorf("ответ Telegram %s: %w", resp.Status, err)
		}
		// A proxy in front of the Bot API refuses with a page of its own.
		reply.ErrorCode = resp.StatusCode
		reply.Parameters.RetryAfter, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
	}
	if !reply.OK || resp.StatusCode >= 300 {
		message := "Telegram ответил " + resp.Status
		if reply.Description != "" {
			message += ": " + reply.Description
		}
		switch {
		case reply.ErrorCode == http.StatusTooManyRequests && resp.StatusCode < 500:
			return &post.Rejection{Message: message, Delay: post.RateLimitDelay(strconv.Itoa(reply.Parameters.RetryAfter))}
		case post.Refused(reply.ErrorCode) && resp.StatusCode < 500:
			return &post.Rejection{Message: message}
		default:
			return errors.New(message)
		}
	}

	return json.Unmarshal(reply.Result, result)
}

type multipartBody struct {
	body        io.Reader
	contentType string
	length      int64
	files       []io.Closer
}

func (m *multipartBody) close() {
	for _, f := range m.files {
		_ = f.Close()
	}
}

// newMultipart streams the files: they can be up to 2 GB.
func newMultipart(payload []byte, files []post.Upload) (*multipartBody, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	var header bytes.Buffer
	form := multipart.NewWriter(&header)
	body := &multipartBody{contentType: form.FormDataContentType()}
	for key, field := range fields {
		value := string(field)
		if strings.HasPrefix(value, `"`) {
			if err := json.Unmarshal(field, &value); err != nil {
				return nil, err
			}
		}
		if err := form.WriteField(key, value); err != nil {
			return nil, err
		}
	}
	var readers []io.Reader
	appendHeader := func() {
		readers = append(readers, bytes.NewReader(bytes.Clone(header.Bytes())))
		body.length += int64(header.Len())
		header.Reset()
	}
	for i, media := range files {
		if _, err := form.CreateFormFile(fileField(i), media.File.Name); err != nil {
			body.close()

			return nil, err
		}
		f, err := media.File.Open()
		if err != nil {
			body.close()

			return nil, err
		}
		appendHeader()
		body.files = append(body.files, f)
		readers = append(readers, io.LimitReader(f, media.File.Size))
		body.length += media.File.Size
	}
	if err := form.Close(); err != nil {
		body.close()

		return nil, err
	}
	appendHeader()
	body.body = io.MultiReader(readers...)

	return body, nil
}

func fileField(i int) string { return "file" + strconv.Itoa(i) }

func rejectedWith(err error, text string) bool {
	return errors.Is(err, post.ErrRejected) && strings.Contains(err.Error(), text)
}
