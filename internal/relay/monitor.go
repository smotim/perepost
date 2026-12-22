package relay

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

const (
	// HealthInterval is how often to check that the bot can do its job.
	HealthInterval = 5 * time.Minute
	// checkParallelism and checkTimeout keep a check of hundreds of channels
	// short without hitting the platforms' rate limits.
	checkParallelism = 8
	checkTimeout     = 30 * time.Second

	pruneInterval = 24 * time.Hour
	// retention is how long posts and their copies are remembered: edits of
	// older posts are not synchronized.
	retention = 180 * 24 * time.Hour
)

// Check is one condition of a healthy service. The name tells problems apart,
// so each is reported once, when it appears.
type Check struct {
	Name string
	Run  func(context.Context) error
}

// Monitor runs the checks. When all pass it POSTs a heartbeat: when the
// heartbeats stop, the bot is down and the monitoring service raises an alarm.
// The admin is told about each new problem once, not every five minutes.
type Monitor struct {
	Store     *store.Store
	Alert     Alert
	Checks    []Check
	Heartbeat string // empty: no heartbeat
	Client    *http.Client

	known  map[string]bool // problems the admin knows about
	pruned time.Time
}

// Run works until ctx is done. Only a storage failure ends it early: what the
// admin has been told could not be saved and would be repeated forever.
func (m *Monitor) Run(ctx context.Context) error {
	for {
		m.prune(ctx)
		err := m.report(ctx)
		if err == nil {
			err = m.check(ctx)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(HealthInterval):
		}
	}
}

func (m *Monitor) prune(ctx context.Context) {
	if time.Since(m.pruned) < pruneInterval {
		return
	}
	removed, err := m.Store.Prune(ctx, time.Now().Add(-retention))
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("не удалось удалить старые записи", "err", err)
		}

		return
	}
	m.pruned = time.Now()
	if removed > 0 {
		slog.Info("старые записи удалены", "posts", removed)
	}
}

// report sends the messages that did not get through to the admin at the time.
func (m *Monitor) report(ctx context.Context) error {
	for {
		saved, err := m.Store.SavedAlert(ctx)
		if err != nil || saved.ID == 0 {
			return err
		}
		// Without the time «остановлен» would look like news after a restart.
		if m.Alert(ctx, fmt.Sprintf("(от %s) %s", saved.Created.UTC().Format("02.01 15:04 UTC"), saved.Text)) != nil {
			return nil // the next try is in HealthInterval
		}
		if err := m.Store.ForgetAlert(ctx, saved.ID); err != nil {
			return err
		}
	}
}

func (m *Monitor) check(ctx context.Context) error {
	errs := runChecks(ctx, m.Checks, checkParallelism, checkTimeout)
	if ctx.Err() != nil {
		return nil // shutting down, not failing
	}
	failing := map[string]bool{}
	var problems, appeared []string
	for i, err := range errs {
		if err == nil {
			continue
		}
		name := m.Checks[i].Name
		failing[name] = m.known[name]
		problems = append(problems, err.Error())
		if !m.known[name] {
			appeared = append(appeared, err.Error())
		}
	}
	if len(problems) > 0 {
		slog.Error("проверка не прошла", "problems", problems)
	}
	if len(appeared) > 0 && m.Alert(ctx, "проверка не прошла, посты могут не пересылаться:"+bullets(appeared)) == nil {
		for name := range failing {
			failing[name] = true
		}
	}
	recovered := len(problems) == 0 && slices.Contains(slices.Collect(maps.Values(m.known)), true)
	m.known = failing
	if len(problems) == 0 && m.Heartbeat != "" {
		m.ping(ctx)
	}
	if !recovered {
		return nil
	}
	slog.Info("проверка снова проходит")

	return m.Alert.Tell(ctx, m.Store, "проверка снова проходит, посты пересылаются")
}

// runChecks runs the checks a few at a time, each with its own timeout. The
// errors match the checks.
func runChecks(ctx context.Context, checks []Check, parallel int, timeout time.Duration) []error {
	errs := make([]error, len(checks))
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, check := range checks {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()

			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			errs[i] = check.Run(ctx)
		})
	}
	wg.Wait()

	return errs
}

// ping is a POST without a body: both GlitchTip and healthchecks.io accept it.
func (m *Monitor) ping(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.Heartbeat, nil)
	if err != nil {
		slog.Error("HEARTBEAT_URL не разобрать", "err", err)

		return
	}
	resp, err := m.Client.Do(req)
	if err != nil {
		slog.Warn("пульс не отправлен", "err", post.WithoutURL(err))

		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		slog.Warn("пульс не принят", "status", resp.Status)
	}
}

// ChannelChecks watches the rights of every channel once and the sources whose
// intake is paused by an unknown publication.
func ChannelChecks(db *store.Store, sources []*Source) []Check {
	var checks []Check
	seen := map[post.Key]bool{}
	for _, src := range sources {
		checks = append(checks,
			Check{fmt.Sprintf("source %s", src.Key), func(ctx context.Context) error { return src.Origin.CheckSource(ctx, src.Channel) }},
			Check{fmt.Sprintf("blocked %s", src.Key), func(ctx context.Context) error { return db.Blocked(ctx, src.Key) }},
		)
		for _, dst := range src.To {
			if !seen[dst.Key] {
				seen[dst.Key] = true
				checks = append(checks, Check{fmt.Sprintf("destination %s", dst.Key), func(ctx context.Context) error { return src.Target.Check(ctx, dst.Channel) }})
			}
		}
	}

	return checks
}
