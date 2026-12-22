package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

const (
	eventPost = "channel_post"
	eventEdit = "edited_channel_post"
)

// Events lists the updates the routes need.
func Events(sync post.Sync) []string {
	if sync.Edits {
		return []string{eventPost, eventEdit}
	}

	return []string{eventPost}
}

type update struct {
	ID   int64           `json:"update_id"`
	Post json.RawMessage `json:"channel_post"`
	Edit json.RawMessage `json:"edited_channel_post"`
}

// accept saves a post of a known channel to the queue.
func accept(ctx context.Context, db *store.Store, sources map[int64]post.Sync, u update) error {
	var head struct {
		ID       int         `json:"message_id"`
		Chat     models.Chat `json:"chat"`
		GroupID  string      `json:"media_group_id"`
		EditDate int64       `json:"edit_date"`
	}
	payload := u.Post
	if len(u.Edit) != 0 {
		payload = u.Edit
	}
	if len(payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(payload, &head); err != nil || head.ID == 0 {
		return post.ErrInvalidUpdate
	}
	sync, ok := sources[head.Chat.ID]
	if !ok {
		return nil
	}
	mid := strconv.Itoa(head.ID)
	source := post.Key{Platform: post.Telegram, ID: head.Chat.ID}
	key := store.MessageKey(mid)
	if head.GroupID != "" {
		key = store.AlbumKey(head.GroupID)
	}
	if len(u.Edit) != 0 {
		if !sync.Edits {
			return nil
		}

		return db.EnqueueChange(ctx, source, store.Change{Kind: eventEdit, Mid: mid, Group: key,
			At: head.EditDate, Sequence: u.ID, Message: payload})
	}

	return db.Enqueue(ctx, source, mid, key, payload, time.Now())
}

// Webhook receives updates over HTTPS and saves them to the queue. broken is
// told when one could not be saved.
func Webhook(secret string, db *store.Store, sources map[int64]post.Sync, broken func(error)) http.Handler {
	return post.ReceiveWebhook("X-Telegram-Bot-Api-Secret-Token", secret, func(ctx context.Context, payload []byte) error {
		var u update
		if err := json.Unmarshal(payload, &u); err != nil {
			return post.ErrInvalidUpdate
		}

		return accept(ctx, db, sources, u)
	}, broken)
}

// Poll receives updates until ctx is done. Only a storage failure ends it early.
func (c *Client) Poll(ctx context.Context, db *store.Store, sources map[int64]post.Sync, events []string, lastPoll *atomic.Int64) error {
	var offset int64
	for ctx.Err() == nil {
		var updates []update
		request, cancel := context.WithTimeout(ctx, 40*time.Second)
		err := c.call(request, "getUpdates", map[string]any{"offset": offset, "timeout": 30, "allowed_updates": events}, nil, &updates)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			slog.Warn("не удалось получить посты Telegram", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(max(2*time.Second, post.Delay(err))):
			}

			continue
		}
		lastPoll.Store(time.Now().UnixNano())
		if len(updates) == 0 {
			// The last request already acknowledged the previous batch.
			// After a week of inactivity Telegram may pick a new random ID.
			offset = 0
		}
		for _, u := range updates {
			err := accept(ctx, db, sources, u)
			switch {
			case errors.Is(err, post.ErrInvalidUpdate):
				slog.Warn("не удалось разобрать событие Telegram", "update", u.ID)
			case err != nil && ctx.Err() != nil:
				return nil // not confirmed: Telegram sends the update again
			case err != nil:
				return err
			}
			// Telegram confirms a batch only on the next request with this offset.
			offset = u.ID + 1
		}
	}

	return nil
}

// Register sets the webhook, or with an empty address makes sure there is none.
// It refuses a bot whose webhook belongs to someone else: Telegram does not
// hand its updates to getUpdates, and replacing it would break whoever set it.
func (c *Client) Register(ctx context.Context, address, secret string, events []string) error {
	hook, err := c.webhookInfo(ctx)
	if err != nil {
		return err
	}
	if hook.URL != "" && hook.URL != address {
		return foreignWebhook(hook.URL)
	}
	if address == "" {
		return nil
	}
	ok, err := c.sdk.SetWebhook(ctx, &bot.SetWebhookParams{
		URL: address, SecretToken: secret, MaxConnections: 1, AllowedUpdates: events,
	})
	if err != nil {
		return fmt.Errorf("не удалось подключить вебхук Telegram: %w", err)
	}
	if !ok {
		return errors.New("регистрация вебхука отклонена Telegram")
	}

	return nil
}

// CheckIntake checks that posts can reach the bot: no foreign webhook while
// polling, and in webhook mode a registered address Telegram can deliver to.
// Delivery errors before since do not count.
func (c *Client) CheckIntake(ctx context.Context, address string, events []string, since time.Time) error {
	hook, err := c.webhookInfo(ctx)
	if err != nil {
		return err
	}
	switch {
	case hook.URL == "" && address == "":
		return nil
	case hook.URL == "":
		return errors.New("вебхук Telegram по TELEGRAM_WEBHOOK_URL не зарегистрирован")
	case hook.URL != address:
		return foreignWebhook(hook.URL)
	case !post.HasEvents(hook.AllowedUpdates, events):
		return errors.New("в подписке Telegram отсутствуют нужные события")
	// The last error stays in the answer after recovery, so it counts only
	// while it is recent and something is still undelivered.
	case hook.PendingUpdateCount > 0 && time.Unix(int64(hook.LastErrorDate), 0).After(since):
		return fmt.Errorf("посты Telegram не доходят до вебхука (%s), ожидают: %d", hook.LastErrorMessage, hook.PendingUpdateCount)
	}

	return nil
}

func (c *Client) webhookInfo(ctx context.Context) (*models.WebhookInfo, error) {
	hook, err := c.sdk.GetWebhookInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("не удалось проверить вебхук Telegram-бота: %w", err)
	}

	return hook, nil
}

func foreignWebhook(address string) error {
	host := "другой адрес" // not the URL itself: it may contain a token
	if u, err := url.Parse(address); err == nil {
		host = u.Host
	}

	return fmt.Errorf("у Telegram-бота настроен вебхук на %s — похоже, токен уже занят другим сервисом. "+
		"Заведите для пересылки отдельного бота", host)
}
