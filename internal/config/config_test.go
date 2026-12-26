package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/smotim/perepost/internal/post"
)

func writeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestSinglePairFromEnvironment(t *testing.T) {
	routes, err := loadRoutes(filepath.Join(t.TempDir(), "missing.yaml"), "@news", "https://max.ru/news")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Origin != post.Telegram ||
		!slices.Equal(routes[0].From, Refs{"@news"}) || !slices.Equal(routes[0].To, Refs{"https://max.ru/news"}) {
		t.Fatalf("routes %+v", routes)
	}
}

func TestRoutesFromFileAcceptChannelOrList(t *testing.T) {
	path := writeConfig(t, `
routes:
  - from: https://t.me/a
    to: https://max.ru/x
  - from: [https://t.me/b, -1001234567890]
    to:
      - https://max.ru/y
      - -71234567
`)
	routes, err := loadRoutes(path, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 ||
		!slices.Equal(routes[1].From, Refs{"https://t.me/b", "-1001234567890"}) ||
		!slices.Equal(routes[1].To, Refs{"https://max.ru/y", "-71234567"}) {
		t.Fatalf("routes %+v", routes)
	}
}

func TestExplicitDirectionsAndDisabledRoutes(t *testing.T) {
	path := writeConfig(t, `
routes:
  - from: "@legacy"
    to: "-1"
    sync_edits: true
  - name: max-to-telegram
    from: {platform: max, channels: [-1, -2]}
    to: {channel: "@legacy", platform: telegram}
    sync_deletes: true
  - enabled: false
    from: {platform: max, channel: "-3"}
    to: {platform: telegram, channel: "@another"}
`)
	routes, err := loadRoutes(path, "", "")
	if err != nil || len(routes) != 2 {
		t.Fatalf("routes=%+v, err=%v", routes, err)
	}
	if routes[0].Origin != post.Telegram || routes[0].Sync != (post.Sync{Edits: true}) {
		t.Errorf("first route %+v", routes[0])
	}
	if routes[1].Origin != post.MAX || routes[1].Name != "max-to-telegram" || routes[1].Sync != (post.Sync{Deletes: true}) ||
		!slices.Equal(routes[1].From, Refs{"-1", "-2"}) || !slices.Equal(routes[1].To, Refs{"@legacy"}) {
		t.Errorf("second route %+v", routes[1])
	}
}

func TestRouteMistakesAreReported(t *testing.T) {
	cases := map[string]struct {
		yaml, telegram, max, want string
	}{
		"typo in a key":      {yaml: "routes:\n  - form: a\n    to: b\n", want: "config.yaml: строка 2: неизвестное поле \"form\""},
		"typo at the top":    {yaml: "route:\n  - from: a\n    to: b\n", want: "route"},
		"repeated key":       {yaml: "routes:\n  - from: a\n    from: b\n    to: c\n", want: "config.yaml: строка 3: поле \"from\" повторяется"},
		"empty route":        {yaml: "routes:\n  - from: a\n", want: "непустые from и to"},
		"blank channel":      {yaml: "routes:\n  - from: [a, ' ']\n    to: b\n", want: "непустые from и to"},
		"no routes":          {yaml: "# nothing yet\n", want: "нет ни одного маршрута"},
		"nothing enabled":    {yaml: "routes:\n  - from: a\n    to: b\n    enabled: false\n", want: "нет включённых маршрутов"},
		"not a route":        {yaml: "routes: [a]\n", want: "config.yaml: строка 1: нужен объект маршрута"},
		"one platform":       {yaml: "routes:\n  - from: a\n    to: {platform: telegram, channel: b}\n", want: "config.yaml: строка 2: from и to должны быть на разных платформах"},
		"unknown platform":   {yaml: "routes:\n  - from: {platform: vk, channel: a}\n    to: b\n", want: "config.yaml: строка 2: platform должен быть telegram или max"},
		"typo in an end":     {yaml: "routes:\n  - from: {platform: max, chanel: a}\n    to: b\n", want: "config.yaml: строка 2: неизвестное или повторное поле \"chanel\""},
		"two platforms":      {yaml: "routes:\n  - from: {platform: max, platform: telegram, channel: a}\n    to: b\n", want: "config.yaml: строка 2: неизвестное или повторное поле \"platform\""},
		"not a channel":      {yaml: "routes:\n  - from: {platform: max, channel: {a: b}}\n    to: b\n", want: "config.yaml: строка 2: нужен канал или список каналов"},
		"telegram deletions": {yaml: "routes:\n  - from: a\n    to: b\n    sync_deletes: true\n", want: "для источников MAX"},
		"both env & file":    {yaml: "routes: []\n", telegram: "@a", max: "b", want: "оставьте что-то одно"},
		"half of a pair":     {telegram: "@a", want: "и TELEGRAM_CHANNEL, и MAX_CHANNEL"},
		"nothing at all":     {want: "маршруты не заданы"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "missing.yaml")
			if c.yaml != "" {
				path = writeConfig(t, c.yaml)
			}
			_, err := loadRoutes(path, c.telegram, c.max)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

// The example is what people start from.
func TestExampleConfigIsValid(t *testing.T) {
	routes, err := loadRoutes(filepath.Join("..", "..", "config.example.yaml"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Origin != post.Telegram || routes[1].Origin != post.MAX {
		t.Fatalf("routes %+v", routes)
	}
}

const secret = "0123456789abcdef"

// setenv describes a working setup in both directions, with the changes on top.
func setenv(t *testing.T, changes map[string]string) {
	t.Helper()
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN": "1:token", "MAX_BOT_TOKEN": "max-token",
		"MAX_WEBHOOK_URL": "https://example.com/perepost/max", "MAX_WEBHOOK_SECRET": secret,
		"TELEGRAM_WEBHOOK_URL": "", "TELEGRAM_WEBHOOK_SECRET": "",
		"WEBHOOK_LISTEN": "", "MAX_WEBHOOK_LISTEN": "",
		"TELEGRAM_CHANNEL": "", "MAX_CHANNEL": "", "TELEGRAM_ADMIN_ID": "", "HEARTBEAT_URL": "", "TELEGRAM_API_URL": "", "STATE_FILE": "",
	}
	if _, single := changes["TELEGRAM_CHANNEL"]; single {
		env["CONFIG_FILE"] = filepath.Join(t.TempDir(), "missing.yaml")
	} else {
		env["CONFIG_FILE"] = writeConfig(t, `
routes:
  - {from: "@news", to: "-7"}
  - from: {platform: max, channel: "-7"}
    to: {platform: telegram, channel: "@news"}
`)
	}
	for key, value := range changes {
		env[key] = value
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
}

func TestLoadReadsTheEnvironment(t *testing.T) {
	setenv(t, map[string]string{
		"TELEGRAM_WEBHOOK_URL": "https://example.com:443/perepost/telegram", "TELEGRAM_WEBHOOK_SECRET": secret + "-",
		"TELEGRAM_ADMIN_ID": " 42 ", "HEARTBEAT_URL": "https://example.com/beat", "TELEGRAM_API_URL": "http://telegram-bot-api:8081/",
		"WEBHOOK_LISTEN": "0.0.0.0:8090", "STATE_FILE": "/var/lib/perepost/perepost.sqlite",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TelegramToken != "1:token" || c.MaxToken != "max-token" || c.AdminID != 42 || c.Heartbeat != "https://example.com/beat" ||
		c.TelegramAPI != "http://telegram-bot-api:8081" || c.StateFile != "/var/lib/perepost/perepost.sqlite" || c.Listen != "0.0.0.0:8090" ||
		c.MAX != (Webhook{"https://example.com/perepost/max", secret}) ||
		c.Telegram != (Webhook{"https://example.com:443/perepost/telegram", secret + "-"}) {
		t.Errorf("config %+v", c)
	}
	if !c.ReceivesFrom(post.Telegram) || !c.ReceivesFrom(post.MAX) {
		t.Errorf("routes %+v", c.Routes)
	}
}

func TestLoadDefaults(t *testing.T) {
	setenv(t, map[string]string{"TELEGRAM_CHANNEL": "@news", "MAX_CHANNEL": "-7", "MAX_WEBHOOK_URL": "", "MAX_WEBHOOK_SECRET": ""})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.StateFile != "perepost.sqlite" || c.Listen != "127.0.0.1:8090" || c.AdminID != 0 || c.ReceivesFrom(post.MAX) {
		t.Errorf("config %+v", c)
	}

	t.Setenv("MAX_WEBHOOK_LISTEN", ":9000") // the name before there were two webhooks
	if c, err = Load(); err != nil || c.Listen != ":9000" {
		t.Errorf("listen %q, %v", c.Listen, err)
	}
}

func TestLoadReportsMistakes(t *testing.T) {
	webhook := map[string]string{"TELEGRAM_WEBHOOK_URL": "https://example.com/perepost/telegram", "TELEGRAM_WEBHOOK_SECRET": secret}
	cases := map[string]struct {
		changes map[string]string
		want    string
	}{
		"no tokens":               {map[string]string{"TELEGRAM_BOT_TOKEN": "", "MAX_BOT_TOKEN": " "}, "TELEGRAM_BOT_TOKEN, MAX_BOT_TOKEN"},
		"admin by name":           {map[string]string{"TELEGRAM_ADMIN_ID": "@me"}, "TELEGRAM_ADMIN_ID"},
		"heartbeat address":       {map[string]string{"HEARTBEAT_URL": "example.com/beat"}, "HEARTBEAT_URL"},
		"bot api address":         {map[string]string{"TELEGRAM_API_URL": "telegram-bot-api:8081"}, "TELEGRAM_API_URL"},
		"max without a webhook":   {map[string]string{"MAX_WEBHOOK_URL": ""}, "MAX_WEBHOOK_URL"},
		"short max secret":        {map[string]string{"MAX_WEBHOOK_SECRET": "short"}, "MAX_WEBHOOK_SECRET"},
		"telegram without a path": {map[string]string{"TELEGRAM_WEBHOOK_URL": "https://example.com/"}, "TELEGRAM_WEBHOOK_URL"},
		"bad telegram secret":     {map[string]string{"TELEGRAM_WEBHOOK_SECRET": "with spaces inside it"}, "TELEGRAM_WEBHOOK_SECRET"},
		"one path for both":       {map[string]string{"TELEGRAM_WEBHOOK_URL": "https://example.com/perepost/max"}, "разные пути"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			changes := map[string]string{}
			for _, set := range []map[string]string{webhook, c.changes} {
				for key, value := range set {
					changes[key] = value
				}
			}
			setenv(t, changes)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

// Neither platform would deliver anything to such an address.
func TestLoadRefusesAWebhookNobodyCanCall(t *testing.T) {
	for _, address := range []string{
		"http://example.com/hook", "https:///hook", "https://user@example.com/hook", "https://example.com:8443/hook",
		"https://example.com/hook?secret=1", "https://example.com/hook#part", "https://exa mple.com/hook",
	} {
		for _, key := range []string{"MAX_WEBHOOK_URL", "TELEGRAM_WEBHOOK_URL"} {
			t.Run(key+" "+address, func(t *testing.T) {
				changes := map[string]string{"TELEGRAM_WEBHOOK_URL": "https://example.com/perepost/telegram", "TELEGRAM_WEBHOOK_SECRET": secret}
				changes[key] = address
				setenv(t, changes)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("err %v", err)
				}
			})
		}
	}
}
