package relay

import (
	"context"
	"log/slog"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

// Resume puts the queue in order at the start, before new posts come: the
// routes may have changed, and the last run may have been interrupted before it
// could tell the admin what became of a post.
func Resume(ctx context.Context, db *store.Store, alert Alert, sources []*Source) error {
	routes := map[post.Key][]post.Key{}
	for _, src := range sources {
		routes[src.Key] = src.destinations()
	}
	if err := db.Reroute(ctx, routes); err != nil {
		return err
	}
	for _, news := range []struct {
		state store.State
		text  string
	}{
		{store.Failed, "посты не отправлены в каналы, которых больше нет в маршрутах"},
		{store.Uncertain, "результат публикации неизвестен (см. README), проверьте эти посты в канале назначения"},
	} {
		deliveries, err := db.Unreported(ctx, news.state)
		if err != nil {
			return err
		}
		if len(deliveries) == 0 {
			continue
		}
		slog.Warn(news.text, "deliveries", names(deliveries))
		if err := alert.Tell(ctx, db, news.text+":"+bullets(names(deliveries))); err != nil {
			return err
		}
		if err := db.Reported(ctx, deliveries...); err != nil {
			return err
		}
	}

	return nil
}
