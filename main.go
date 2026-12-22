// Perepost forwards channel posts between Telegram and MAX.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/smotim/perepost/internal/config"
	"github.com/smotim/perepost/internal/max"
	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
	"github.com/smotim/perepost/internal/telegram"
)

// version is set at build time (-ldflags "-X main.version=1.2.3"). A binary
// built from the module (go install …@v1.2.3) takes it from the build info.
var version = "dev"

const (
	// Least time between two requests to one channel.
	telegramPace = time.Second
	maxPace      = 500 * time.Millisecond
)

func main() {
	if info, ok := debug.ReadBuildInfo(); ok && version == "dev" && strings.HasPrefix(info.Main.Version, "v") {
		version = strings.TrimPrefix(info.Main.Version, "v")
	}
	showVersion := flag.Bool("version", false, "print the version and exit")
	redeliver := flag.Bool("redeliver", false, "send an undelivered post again: SOURCE POST DESTINATION")
	resolve := flag.Bool("resolve-delivery", false, "close a delivery you have completed or given up by hand: SOURCE POST DESTINATION none|ID [ID...]")
	resolveUncertain := flag.Bool("resolve-uncertain", false, "alias for -resolve-delivery")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)

		return
	}

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel()})))
	start := serve
	switch {
	case *redeliver:
		start = func() error { return redeliverPost(flag.Args()) }
	case *resolve || *resolveUncertain:
		start = func() error { return resolveDelivery(flag.Args()) }
	}
	if err := start(); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func logLevel() slog.Level {
	if strings.EqualFold(os.Getenv("LOG_LEVEL"), "debug") {
		return slog.LevelDebug
	}

	return slog.LevelInfo
}

func resolveDelivery(args []string) error {
	if len(args) < 4 || (args[3] == "none" && len(args) != 4) {
		return errors.New("укажите SOURCE POST DESTINATION и none или id опубликованных сообщений")
	}
	ids := args[3:]
	if ids[0] == "none" {
		ids = nil
	}

	return withStore("публикация закрыта, запустите perepost", func(ctx context.Context, db *store.Store) error {
		return db.Resolve(ctx, args[0], args[1], args[2], ids)
	})
}

func redeliverPost(args []string) error {
	if len(args) != 3 {
		return errors.New("укажите SOURCE POST DESTINATION")
	}

	return withStore("пост возвращён в очередь, запустите perepost", func(ctx context.Context, db *store.Store) error {
		return db.Redeliver(ctx, args[0], args[1], args[2])
	})
}

// withStore runs a recovery command on the database of the stopped service.
func withStore(done string, command func(context.Context, *store.Store) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := store.Open(ctx, config.StateFile())
	if err != nil {
		return err
	}
	defer db.Close()
	if err := command(ctx, db); err != nil {
		return err
	}
	slog.Info(done)

	return nil
}

// serve runs the service until a stop signal, starting again when the routes change.
func serve() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	slog.Info("perepost", "version", version)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		err := run(ctx, stop, cfg)
		if !errors.Is(err, errReload) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func run(ctx context.Context, stopSignals func(), cfg config.Config) error {
	db, err := store.Open(ctx, cfg.StateFile)
	if err != nil {
		return fmt.Errorf("не удалось открыть STATE_FILE: %w", err)
	}
	defer db.Close()
	tg, err := telegram.New(cfg.TelegramToken, telegram.Options{LocalURL: cfg.TelegramAPI, Pace: telegramPace})
	if err != nil {
		return err
	}
	options := max.Options{Pace: maxPace}
	if cfg.ReceivesFrom(post.MAX) {
		options.MediaDir = cfg.StateFile + ".media"
	}
	mx, err := max.New(cfg.MaxToken, options)
	if err != nil {
		return err
	}
	s := &service{cfg: cfg, db: db, telegram: tg, max: mx}

	return s.run(ctx, stopSignals)
}
