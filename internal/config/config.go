// Package config reads the settings: secrets and monitoring from the environment,
// routes from a YAML file.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/smotim/perepost/internal/post"
)

// Config holds everything the bot needs to start. Secrets and monitoring come
// from the environment, routes from a YAML file — or from two variables when
// there is a single pair of channels.
type Config struct {
	TelegramToken string
	MaxToken      string
	AdminID       int64  // Telegram user to report failures to; 0 — nobody
	Heartbeat     string // URL to POST to after every successful health check
	TelegramAPI   string // own Bot API server (--local mode): files up to 2 GB instead of 20 MB
	StateFile     string
	Listen        string // common listener of the webhooks
	Telegram, MAX Webhook
	Routes        []Route
}

// Webhook is an address a platform sends updates to. Without a URL Telegram
// is polled.
type Webhook struct{ URL, Secret string }

// Route sends every post of each "from" channel to each "to" channel.
type Route struct {
	Name     string
	From     Refs
	To       Refs
	Origin   post.Platform
	Sync     post.Sync
	disabled bool
}

// ReceivesFrom reports whether any route starts on the platform.
func (c Config) ReceivesFrom(platform post.Platform) bool {
	return slices.ContainsFunc(c.Routes, func(r Route) bool { return r.Origin == platform })
}

var validWebhookSecret = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,256}$`)

// mistake is something wrong with a route, on a line of the file.
type mistake struct {
	line int
	text string
}

func (m mistake) Error() string { return fmt.Sprintf("строка %d: %s", m.line, m.text) }

func (r *Route) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return mistake{node.Line, "нужен объект маршрута"}
	}
	platforms := [2]post.Platform{post.Telegram, post.MAX}
	seen := map[string]bool{}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if seen[key] {
			return mistake{value.Line, fmt.Sprintf("поле %q повторяется", key)}
		}
		seen[key] = true
		var err error
		switch key {
		case "name":
			err = value.Decode(&r.Name)
		case "enabled":
			enabled := true
			err = value.Decode(&enabled)
			r.disabled = !enabled
		case "sync_edits":
			err = value.Decode(&r.Sync.Edits)
		case "sync_deletes":
			err = value.Decode(&r.Sync.Deletes)
		case "from":
			err = decodeEndpoint(value, &r.From, &platforms[0])
		case "to":
			err = decodeEndpoint(value, &r.To, &platforms[1])
		default:
			return mistake{value.Line, fmt.Sprintf("неизвестное поле %q", key)}
		}
		if err != nil {
			return err
		}
	}
	if platforms[0] == platforms[1] {
		return mistake{node.Line, "from и to должны быть на разных платформах"}
	}
	r.Origin = platforms[0]

	return nil
}

func decodeEndpoint(node *yaml.Node, channels *Refs, p *post.Platform) error {
	if node.Kind != yaml.MappingNode {
		return node.Decode(channels)
	}
	seenPlatform, seenChannels := false, false
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		switch {
		case key == "platform" && !seenPlatform:
			*p = post.Platform(value.Value)
			seenPlatform = true
		case (key == "channel" || key == "channels") && !seenChannels:
			if err := value.Decode(channels); err != nil {
				return err
			}
			seenChannels = true
		default:
			return mistake{value.Line, fmt.Sprintf("неизвестное или повторное поле %q", key)}
		}
	}
	if !seenPlatform || (*p != post.Telegram && *p != post.MAX) {
		return mistake{node.Line, "platform должен быть telegram или max"}
	}

	return nil
}

// Refs is a channel or a list of channels: a link, @name or numeric id.
type Refs []string

func (r *Refs) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		*r = Refs{node.Value}

		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*r = list

		return nil
	}

	return mistake{node.Line, "нужен канал или список каналов"}
}

// Load reads and checks the settings.
func Load() (Config, error) {
	env := func(key string) string { return strings.TrimSpace(os.Getenv(key)) }

	c := Config{
		TelegramToken: env("TELEGRAM_BOT_TOKEN"),
		MaxToken:      env("MAX_BOT_TOKEN"),
		Heartbeat:     env("HEARTBEAT_URL"),
		TelegramAPI:   strings.TrimSuffix(env("TELEGRAM_API_URL"), "/"),
		StateFile:     StateFile(),
		MAX:           Webhook{URL: env("MAX_WEBHOOK_URL"), Secret: env("MAX_WEBHOOK_SECRET")},
		Telegram:      Webhook{URL: env("TELEGRAM_WEBHOOK_URL"), Secret: env("TELEGRAM_WEBHOOK_SECRET")},
		Listen:        env("MAX_WEBHOOK_LISTEN"),
	}
	var missing []string
	if c.TelegramToken == "" {
		missing = append(missing, "TELEGRAM_BOT_TOKEN")
	}
	if c.MaxToken == "" {
		missing = append(missing, "MAX_BOT_TOKEN")
	}
	if len(missing) > 0 {
		return c, fmt.Errorf("не заданы переменные окружения: %s", strings.Join(missing, ", "))
	}

	if v := env("TELEGRAM_ADMIN_ID"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return c, fmt.Errorf("TELEGRAM_ADMIN_ID — числовой id пользователя Telegram, а не %q", v)
		}
		c.AdminID = id
	}
	if u, err := url.Parse(c.Heartbeat); c.Heartbeat != "" && (err != nil || (u.Scheme != "https" && u.Scheme != "http")) {
		return c, errors.New("HEARTBEAT_URL — адрес вида https://…")
	}
	if u, err := url.Parse(c.TelegramAPI); c.TelegramAPI != "" && (err != nil || (u.Scheme != "https" && u.Scheme != "http")) {
		return c, errors.New("TELEGRAM_API_URL — адрес сервера Bot API вида http://telegram-bot-api:8081")
	}

	path := env("CONFIG_FILE")
	if path == "" {
		path = "config.yaml"
	}
	routes, err := loadRoutes(path, env("TELEGRAM_CHANNEL"), env("MAX_CHANNEL"))
	c.Routes = routes
	if err != nil {
		return c, err
	}
	if c.Listen == "" {
		c.Listen = cmp.Or(env("WEBHOOK_LISTEN"), "127.0.0.1:8090")
	}
	if c.Telegram.URL != "" {
		u, err := url.Parse(c.Telegram.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
			u.Path == "" || u.Path == "/" || (u.Port() != "" && u.Port() != "443") {
			return c, errors.New("TELEGRAM_WEBHOOK_URL — публичный HTTPS-адрес с отдельным путём на порту 443")
		}
		if !validWebhookSecret.MatchString(c.Telegram.Secret) {
			return c, errors.New("TELEGRAM_WEBHOOK_SECRET — 16–256 символов из A–Z, a–z, 0–9, _ и -")
		}
		if maxURL, err := url.Parse(c.MAX.URL); err == nil && maxURL.Path == u.Path {
			return c, errors.New("MAX и Telegram нужны разные пути вебхуков")
		}
	}
	if c.ReceivesFrom(post.MAX) {
		u, err := url.Parse(c.MAX.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" ||
			(u.Port() != "" && u.Port() != "443") {
			return c, errors.New("MAX_WEBHOOK_URL — публичный HTTPS-адрес вебхука на порту 443 без параметров")
		}
		if !validWebhookSecret.MatchString(c.MAX.Secret) {
			return c, errors.New("MAX_WEBHOOK_SECRET — 16–256 символов из A–Z, a–z, 0–9, _ и -")
		}
	}

	return c, nil
}

// loadRoutes takes a single pair from TELEGRAM_CHANNEL and MAX_CHANNEL, or all
// routes from the YAML file at path. Both at once is an error: it is unclear
// which one the user meant.
func loadRoutes(path, telegramChannel, maxChannel string) ([]Route, error) {
	if telegramChannel != "" || maxChannel != "" {
		if telegramChannel == "" || maxChannel == "" {
			return nil, errors.New("для одной пары каналов задайте и TELEGRAM_CHANNEL, и MAX_CHANNEL")
		}
		if _, err := os.Stat(path); err == nil {
			return nil, fmt.Errorf("маршруты заданы и в TELEGRAM_CHANNEL/MAX_CHANNEL, и в %s — оставьте что-то одно", path)
		}

		return []Route{{From: Refs{telegramChannel}, To: Refs{maxChannel}, Origin: post.Telegram}}, nil
	}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("маршруты не заданы: создайте %s (пример — config.example.yaml) или задайте TELEGRAM_CHANNEL и MAX_CHANNEL", path)
	}
	if err != nil {
		return nil, err
	}

	var file struct {
		Routes []Route `yaml:"routes"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true) // a typo like "form:" must not silently drop a route
	err = decoder.Decode(&file)
	if wrapped, ok := errors.AsType[*yaml.LoadError](err); ok {
		// yaml adds the line the route starts on, a mistake names its own
		if own, ok := errors.AsType[mistake](wrapped); ok {
			err = own
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(file.Routes) == 0 {
		return nil, fmt.Errorf("%s: в routes нет ни одного маршрута", path)
	}
	active := make([]Route, 0, len(file.Routes))
	for i, r := range file.Routes {
		if r.disabled {
			continue
		}
		if r.Sync.Deletes && r.Origin != post.MAX {
			return nil, fmt.Errorf("%s: маршрут %d: sync_deletes доступен для источников MAX", path, i+1)
		}
		for _, list := range []Refs{r.From, r.To} {
			if len(list) == 0 || slices.ContainsFunc(list, func(ref string) bool { return strings.TrimSpace(ref) == "" }) {
				return nil, fmt.Errorf("%s: у маршрута %d нужны непустые from и to", path, i+1)
			}
		}
		active = append(active, r)
	}
	if len(active) == 0 {
		return nil, fmt.Errorf("%s: нет включённых маршрутов", path)
	}

	return active, nil
}

// StateFile is the database path. The recovery commands need only it.
func StateFile() string {
	return cmp.Or(strings.TrimSpace(os.Getenv("STATE_FILE")), "perepost.sqlite")
}
