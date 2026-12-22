package max

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/max-messenger/max-bot-api-client-go/v2/model"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

const (
	eventPost = "message_created"
	eventEdit = "message_edited"
)

// Events lists the updates the routes need.
func Events(sync post.Sync) []string {
	events := []string{eventPost}
	if sync.Edits {
		events = append(events, eventEdit)
	}
	if sync.Deletes {
		events = append(events, store.ChangeRemoved)
	}

	return events
}

// Webhook receives updates over HTTPS and saves them to the queue. broken is
// told when one could not be saved.
func Webhook(secret string, db *store.Store, sources map[int64]post.Sync, broken func(error)) http.Handler {
	return post.ReceiveWebhook("X-Max-Bot-Api-Secret", secret, func(ctx context.Context, payload []byte) error {
		var update struct {
			Type      string          `json:"update_type"`
			Message   json.RawMessage `json:"message"`
			Timestamp int64           `json:"timestamp"`
			ChatID    int64           `json:"chat_id"`
			MessageID string          `json:"message_id"`
		}
		if err := json.Unmarshal(payload, &update); err != nil {
			slog.Warn("не удалось разобрать событие MAX", "type", update.Type, "err", err)

			return post.ErrInvalidUpdate
		}
		if update.Type == store.ChangeRemoved {
			if sources[update.ChatID].Deletes && update.MessageID != "" {
				return db.EnqueueChange(ctx, post.Key{Platform: post.MAX, ID: update.ChatID},
					store.Change{Kind: store.ChangeRemoved, Mid: update.MessageID, At: update.Timestamp})
			}

			return nil
		}
		if update.Type != eventPost && update.Type != eventEdit {
			return nil
		}
		var head struct {
			Recipient struct {
				ChatID   int64           `json:"chat_id"`
				ChatType model.ChatType  `json:"chat_type"`
				PostID   json.RawMessage `json:"post_id"`
			} `json:"recipient"`
			Body struct{ Mid string } `json:"body"`
		}
		if err := json.Unmarshal(update.Message, &head); err != nil {
			slog.Warn("не удалось разобрать заголовок поста MAX", "type", update.Type, "err", err)

			return post.ErrInvalidUpdate
		}
		id := head.Recipient.ChatID
		sync, ok := sources[id]
		if !ok || head.Recipient.ChatType != model.ChatTypeChannel {
			return nil
		}
		mid := head.Body.Mid
		if mid == "" && len(head.Recipient.PostID) > 0 {
			if err := json.Unmarshal(head.Recipient.PostID, &mid); err != nil {
				var number json.Number
				if err := json.Unmarshal(head.Recipient.PostID, &number); err != nil {
					slog.Warn("не удалось разобрать идентификатор поста MAX", "type", update.Type, "err", err)

					return post.ErrInvalidUpdate
				}
				mid = number.String()
			}
		}
		if mid == "" {
			slog.Warn("MAX прислал пост без идентификатора", "chat_id", id)

			return nil
		}
		source := post.Key{Platform: post.MAX, ID: id}
		if update.Type == eventEdit {
			if !sync.Edits {
				return nil
			}

			return db.EnqueueChange(ctx, source, store.Change{Kind: eventEdit, Mid: mid, At: update.Timestamp, Message: update.Message})
		}

		return db.Enqueue(ctx, source, mid, store.MessageKey(mid), update.Message, time.Now())
	}, broken)
}

// Register makes sure the bot is subscribed to the events and reports whether
// it already was. MAX drops a subscription whose endpoint has not answered for
// 8 hours, so this runs on every health check. MAX does not show the secret of
// a subscription: renew subscribes again when it may be another one. A
// subscription under another address belongs to someone else and stays.
func (c *Client) Register(ctx context.Context, address, secret string, events []string, renew bool) (existed bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	current, err := c.sdk.Subscriptions.GetSubscriptions(ctx)
	if err != nil {
		return false, fmt.Errorf("не удалось проверить вебхук MAX: %w", post.WithoutURL(err))
	}
	at := slices.IndexFunc(current.Subscriptions, func(s model.Subscription) bool { return s.URL == address })
	if at < 0 && len(current.Subscriptions) > 0 {
		return false, errors.New("у бота MAX уже есть подписка на другой адрес. Если вы сменили MAX_WEBHOOK_URL, удалите старую, " +
			"если вебхук нужен другому сервису, заведите для perepost отдельного бота (см. README)")
	}
	version := ""
	if at >= 0 {
		ours := current.Subscriptions[at]
		if !renew && post.HasEvents(ours.UpdateTypes, events) {
			return true, nil
		}
		version, events = ours.Version, slices.Clone(events)
		for _, event := range ours.UpdateTypes { // somebody may have added others on purpose
			if !slices.Contains(events, event) {
				events = append(events, event)
			}
		}
	}
	result, err := c.sdk.Subscriptions.Subscribe(ctx, address, secret, events, version)
	if err != nil {
		return false, fmt.Errorf("не удалось подключить вебхук MAX: %w", post.WithoutURL(err))
	}
	if !result.Success {
		return false, errors.New("MAX отклонил регистрацию вебхука")
	}

	return at >= 0, nil
}
