package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/smotim/perepost/internal/config"
	"github.com/smotim/perepost/internal/max"
	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/relay"
	"github.com/smotim/perepost/internal/store"
	"github.com/smotim/perepost/internal/telegram"
)

const (
	// setupTimeout bounds finding every channel at startup.
	setupTimeout = 5 * time.Minute
	// shutdownGrace is how long to keep sending already received posts on shutdown.
	shutdownGrace = 50 * time.Second
	// startNote is where the reasons of the failed starts since the last
	// successful one are saved.
	startNote = "startup failure"
	// subscriptionNote is where the subscription to MAX is remembered.
	subscriptionNote = "max subscription"
)

// digits in the same error differ between restarts: ports, addresses, delays.
var digits = regexp.MustCompile(`\d+`)

// intake is what the bot receives from one platform.
type intake struct {
	config.Webhook
	sources map[int64]post.Sync
	events  []string
}

// service relays posts over one set of routes. When a missing channel appears,
// a new service starts with fresh ones.
type service struct {
	cfg      config.Config
	db       *store.Store
	telegram *telegram.Client
	max      *max.Client

	// The rest is filled by start.
	sources               []*relay.Source
	absent                []reference
	fromTelegram, fromMax intake

	failed   chan error   // why the service cannot go on, see fail
	server   *http.Server // nil when nothing arrives by webhook
	lastPoll atomic.Int64 // Unix nanoseconds of the last answer to getUpdates
}

func (s *service) platforms() platforms {
	return platforms{post.Telegram: s.telegram, post.MAX: s.max}
}

func (s *service) polling() bool {
	return len(s.fromTelegram.sources) > 0 && s.fromTelegram.URL == ""
}

// start finds the channels and opens the intake. Received posts wait in the
// queue until run gets to them.
func (s *service) start(ctx context.Context) error {
	s.failed = make(chan error, 1)
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	var err error
	if s.sources, s.absent, err = connect(ctx, s.platforms(), s.db, s.cfg.Routes); err != nil {
		return err
	}
	if err := relay.Resume(ctx, s.db, s.alert, s.sources); err != nil {
		return err
	}
	sources := syncOf(s.sources, post.Telegram)
	s.fromTelegram = intake{s.cfg.Telegram, sources, telegram.Events(union(sources))}
	sources = syncOf(s.sources, post.MAX)
	s.fromMax = intake{s.cfg.MAX, sources, max.Events(union(sources))}
	if err := s.listen(ctx); err != nil {
		return err
	}
	if err := s.register(ctx); err != nil {
		return err
	}
	_, err = s.db.SetNote(ctx, startNote, "")

	return err
}

// webhooks serves each platform on its own path.
type webhooks map[string]http.Handler

func (h webhooks) add(address string, handler http.Handler) {
	u, _ := url.Parse(address) // validated by config
	h[cmp.Or(u.EscapedPath(), "/")] = handler
}

func (h webhooks) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	handler := h[req.URL.EscapedPath()]
	if handler == nil {
		http.NotFound(w, req)

		return
	}
	handler.ServeHTTP(w, req)
}

// listen starts the server before the webhooks are registered: the platforms
// may call at once.
func (s *service) listen(ctx context.Context) error {
	handlers := webhooks{}
	if len(s.fromMax.sources) > 0 {
		handlers.add(s.fromMax.URL, max.Webhook(s.fromMax.Secret, s.db, s.fromMax.sources, s.fail))
	}
	if len(s.fromTelegram.sources) > 0 && !s.polling() {
		handlers.add(s.fromTelegram.URL, telegram.Webhook(s.fromTelegram.Secret, s.db, s.fromTelegram.sources, s.fail))
	}
	if len(handlers) == 0 {
		return nil
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.cfg.Listen)
	if err != nil {
		return fmt.Errorf("не удалось открыть WEBHOOK_LISTEN: %w", err)
	}
	s.server = &http.Server{
		Addr: listener.Addr().String(), Handler: handlers,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second,
	}
	slog.Info("принимаю вебхуки", "address", s.server.Addr)
	go func() {
		if err := s.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			s.fail(fmt.Errorf("приём вебхуков остановлен: %w", err))
		}
	}()

	return nil
}

func (s *service) register(ctx context.Context) error {
	if in := s.fromTelegram; len(in.sources) > 0 {
		if err := s.telegram.Register(ctx, in.URL, in.Secret, in.events); err != nil {
			return err
		}
	}
	if len(s.fromMax.sources) > 0 {
		return s.registerMax(ctx)
	}

	return nil
}

// registerMax subscribes to the posts of MAX at startup, and every health check
// makes sure the subscription is still there. A note tells whether MAX has
// dropped it, also while the bot was down, and whether the secret has changed
// since: MAX does not show it.
func (s *service) registerMax(ctx context.Context) error {
	in := s.fromMax
	last, err := s.db.Note(ctx, subscriptionNote)
	if err != nil {
		return err
	}
	current := fmt.Sprintf("%s %x", in.URL, sha256.Sum256([]byte(in.Secret)))
	existed, err := s.max.Register(ctx, in.URL, in.Secret, in.events, last != current)
	if err != nil {
		return err
	}
	if !existed && strings.HasPrefix(last, in.URL+" ") {
		slog.Warn("подписка MAX пропала и подключена заново")
		if err := s.tell(ctx, "MAX отключил вебхук, подписка восстановлена. Посты, вышедшие в MAX за это время, могли не дойти: "+
			"проверьте канал и доступность MAX_WEBHOOK_URL"); err != nil {
			return err
		}
	}
	_, err = s.db.SetNote(ctx, subscriptionNote, current)

	return err
}

// fail stops the service. It does not wait, and only the first reason counts.
func (s *service) fail(err error) {
	if err == nil {
		return
	}
	select {
	case s.failed <- err:
	default:
	}
}

// run relays posts until ctx is done, something breaks or a missing channel
// appears.
func (s *service) run(ctx context.Context, stopSignals func()) error {
	defer s.close()
	if err := s.start(ctx); err != nil {
		if ctx.Err() != nil {
			return nil // stopped before it could start
		}
		s.tellFailedStart(ctx, err)

		return err
	}
	routes := describe(s.sources)
	slog.Info("пересылаю посты", "routes", routes)

	receiving, stopReceiving := context.WithCancel(ctx)
	defer stopReceiving()
	// Sending outlives the stop signal: posts already received get delivered.
	sending, abort := context.WithCancel(context.WithoutCancel(ctx))
	defer abort()
	received := make(chan struct{}) // closed when no more posts can come
	idle := make(chan struct{})     // closed when every worker has finished
	r := relay.New(s.db, s.alert)
	var workers, others sync.WaitGroup
	for _, src := range s.sources {
		workers.Go(func() { s.fail(r.Run(sending, src, received)) })
	}
	go func() {
		workers.Wait()
		close(idle)
	}()
	s.lastPoll.Store(time.Now().UnixNano())
	if in := s.fromTelegram; s.polling() {
		others.Go(func() { s.fail(s.telegram.Poll(receiving, s.db, in.sources, in.events, &s.lastPoll)) })
	}
	appeared := make(chan struct{}, 1)
	others.Go(func() {
		if err := s.alert(receiving, fmt.Sprintf("запущен, версия %s:\n%s", version, routes)); err != nil && receiving.Err() == nil {
			slog.Warn("написать на TELEGRAM_ADMIN_ID не получилось: откройте бота в Telegram и нажмите «Старт»")
		}
		monitor := &relay.Monitor{
			Store: s.db, Alert: s.alert, Heartbeat: s.cfg.Heartbeat, Client: &http.Client{Timeout: 30 * time.Second},
			Checks: s.checks(func() {
				select {
				case appeared <- struct{}{}:
				default:
				}
			}),
		}
		s.fail(monitor.Run(receiving))
	})

	var failure error
	reloading := false
	select {
	case <-ctx.Done():
	case failure = <-s.failed:
	case <-appeared:
		slog.Info("появился недоступный канал, перечитываю маршруты")
		// A long upload may be going on: it is not interrupted, and posts are
		// received meanwhile.
		r.Stop()
		select {
		case <-ctx.Done():
		case failure = <-s.failed:
		case <-idle:
			reloading = true
		}
	}
	if !reloading {
		stopSignals() // a second interrupt must stop the process even while it drains
		slog.Info("останавливаюсь, досылаю полученные посты")
	}
	stopReceiving()
	deadline := time.AfterFunc(shutdownGrace, func() {
		slog.Info("время вышло, оставшиеся посты сохранены в очереди")
		abort()
	})
	defer deadline.Stop()
	s.shutdown()
	others.Wait()
	close(received)
	<-idle

	if failure == nil {
		select {
		case failure = <-s.failed: // it broke while the rest was being sent
		default:
		}
	}
	if failure != nil {
		if err := s.tell(context.WithoutCancel(ctx), fmt.Sprintf("остановлен: %v", failure)); err != nil {
			slog.Error("не удалось сохранить сообщение администратору", "err", err)
		}

		return failure
	}
	if reloading {
		return errReload
	}

	return nil
}

// shutdown lets the requests that are being saved finish.
func (s *service) shutdown() {
	if s.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.server.Shutdown(ctx); err != nil {
		s.close()
	}
}

func (s *service) close() {
	if s.server != nil {
		_ = s.server.Close()
	}
}

// tellFailedStart writes to the admin once about each reason: the supervisor
// restarts the bot every few seconds until a start succeeds.
func (s *service) tellFailedStart(ctx context.Context, reason error) {
	told, err := s.db.Note(ctx, startNote)
	text := digits.ReplaceAllString(reason.Error(), "")
	if err != nil || strings.Contains(told, text) {
		return
	}
	if s.alert(ctx, fmt.Sprintf("не запускается: %v", reason)) == nil {
		_, _ = s.db.SetNote(ctx, startNote, told+"\n"+text) // if it is not saved, the next start tells again
	}
}

// tell writes to the admin what must not get lost.
func (s *service) tell(ctx context.Context, text string) error {
	return relay.Alert(s.alert).Tell(ctx, s.db, text)
}

// alert writes to the admin in Telegram when TELEGRAM_ADMIN_ID is set.
func (s *service) alert(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.cfg.AdminID == 0 {
		return nil
	}
	if runes := []rune(text); len(runes) > 3000 {
		text = string(runes[:3000]) + "…\nЦеликом есть в журнале."
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := s.telegram.Notify(ctx, s.cfg.AdminID, "perepost: "+text)
	if err != nil {
		slog.Warn("не удалось написать администратору", "err", err)
	}

	return err
}

// checks lists everything that has to hold for posts to get through. appeared
// is called when a missing channel is found.
func (s *service) checks(appeared func()) []relay.Check {
	started := time.Now()
	checks := relay.ChannelChecks(s.db, s.sources)
	checks = append(checks, absentChecks(s.platforms(), s.absent, appeared)...)
	if in := s.fromTelegram; len(in.sources) > 0 {
		checks = append(checks, relay.Check{Name: "telegram intake", Run: func(ctx context.Context) error {
			// While the bot was down Telegram could not deliver either: that is over.
			since := time.Now().Add(-2 * relay.HealthInterval)
			if since.Before(started) {
				since = started
			}

			return s.telegram.CheckIntake(ctx, in.URL, in.events, since)
		}})
	}
	if s.polling() {
		checks = append(checks, relay.Check{Name: "telegram polling", Run: func(context.Context) error {
			if time.Since(time.Unix(0, s.lastPoll.Load())) > 2*relay.HealthInterval {
				return fmt.Errorf("приём постов Telegram не отвечает дольше %s", 2*relay.HealthInterval)
			}

			return nil
		}})
	}
	if len(s.fromMax.sources) > 0 {
		checks = append(checks, relay.Check{Name: "max intake", Run: s.registerMax})
	}

	return checks
}
