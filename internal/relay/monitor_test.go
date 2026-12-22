package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/smotim/perepost/internal/post"
)

func (b *bench) checkOnce(t *testing.T, m *Monitor) {
	t.Helper()
	if err := m.check(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestMonitorTellsAboutThePastInOrder(t *testing.T) {
	b := newBench(t)
	for _, text := range []string{"one", "two"} {
		if err := b.db.SaveAlert(t.Context(), text); err != nil {
			t.Fatal(err)
		}
	}
	m := &Monitor{Store: b.db, Alert: b.alert}
	b.setAlertErr(errDown)
	b.report(t, m)
	b.expectAlerts(t)
	b.setAlertErr(nil)
	b.report(t, m)
	b.report(t, m)
	b.expectAlerts(t, " UTC) one", " UTC) two")
}

func TestMonitorWorksUntilItIsStoppedOrTheStorageFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		stopped, stop := context.WithCancel(t.Context())
		stop()
		if err := (&Monitor{Store: b.db, Alert: b.alert}).Run(stopped); err != nil {
			t.Fatalf("a shutdown is not a failure: %v", err)
		}

		var rounds atomic.Int32
		m := &Monitor{Store: b.db, Alert: b.alert, Checks: []Check{{"a", func(context.Context) error {
			rounds.Add(1)

			return nil
		}}}}
		result := make(chan error, 1)
		go func() { result <- m.Run(t.Context()) }()
		time.Sleep(2*HealthInterval + time.Second)
		if n := rounds.Load(); n != 3 {
			t.Fatalf("%d rounds in two intervals", n)
		}
		b.db.Close()
		if err := <-result; err == nil {
			t.Fatal("a broken storage must stop the service")
		}
	})
}

// Edits of posts older than the retention are not synchronized any more.
func TestMonitorForgetsOldPosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		m := &Monitor{Store: b.db, Alert: b.alert}
		b.post(t, note{ID: 1, Text: "old"})
		b.mustDrain(t)
		time.Sleep(retention - time.Hour)
		b.post(t, note{ID: 2, Text: "recent"})
		b.mustDrain(t)
		for range 2 {
			m.prune(t.Context())
			time.Sleep(pruneInterval)
		}
		b.change(t, edited, note{ID: 1, Text: "new"}, 1)
		b.change(t, edited, note{ID: 2, Text: "new"}, 1)
		b.mustDrain(t)
		b.expect(t, "send max:-42 old", "send max:-42 recent", "edit copy.2 new")
	})
}

// The worker tells about the post when it is done with every destination. A
// round of the monitor can come before that.
func TestMonitorLeavesThePostInHandToTheWorker(t *testing.T) {
	b := newBench(t, first, second)
	m := &Monitor{Store: b.db, Alert: b.alert}
	b.send = func(channel post.Key, _ string) error {
		if channel == first {
			return errors.New("response lost")
		}
		b.report(t, m)

		return nil
	}
	b.post(t, note{ID: 1, Text: "post"})
	b.mustDrain(t)
	b.report(t, m)
	b.expectAlerts(t, "response lost")
}

func TestMonitorReportsEachProblemOnce(t *testing.T) {
	b := newBench(t)
	failing := map[string]bool{}
	check := func(name string) Check {
		return Check{name, func(context.Context) error {
			if failing[name] {
				return errors.New("сломано " + name)
			}

			return nil
		}}
	}
	m := &Monitor{Store: b.db, Alert: b.alert, Checks: []Check{check("a"), check("b")}}
	step := func(names ...string) {
		t.Helper()
		for name := range failing {
			failing[name] = false
		}
		for _, name := range names {
			failing[name] = true
		}
		b.checkOnce(t, m)
	}
	step()
	b.expectAlerts(t)
	step("a")
	step("a")
	b.expectAlerts(t, "сломано a")
	step("a", "b") // the second problem used to be muted by the first
	b.expectAlerts(t, "сломано a", "сломано b")
	if strings.Contains(b.alerted()[1], "сломано a") {
		t.Fatalf("a known problem repeated: %q", b.alerted()[1])
	}
	step("b")
	step()
	step()
	b.expectAlerts(t, "сломано a", "сломано b", "снова проходит")
}

func TestMonitorRepeatsALostAlert(t *testing.T) {
	b := newBench(t)
	failure := errDown
	m := &Monitor{Store: b.db, Alert: b.alert, Checks: []Check{{"a", func(context.Context) error { return failure }}}}
	b.setAlertErr(errDown)
	b.checkOnce(t, m)
	b.setAlertErr(nil)
	b.checkOnce(t, m)
	b.checkOnce(t, m)
	b.expectAlerts(t, errDown.Error())

	failure = nil
	b.setAlertErr(errDown)
	b.checkOnce(t, m)
	b.setAlertErr(nil)
	b.checkOnce(t, m)
	b.report(t, m)
	b.expectAlerts(t, errDown.Error(), "снова проходит")
}

func TestChannelChecksCoverEveryChannelOnce(t *testing.T) {
	b := newBench(t, first, second)
	other := *b.src
	other.ID = -101
	other.To = b.src.To[:1]
	var names []string
	for _, check := range ChannelChecks(b.db, []*Source{b.src, &other}) {
		names = append(names, check.Name)
		if err := check.Run(t.Context()); err != nil {
			t.Error(err)
		}
	}
	want := []string{"source telegram:-100", "blocked telegram:-100", "destination max:-42", "destination max:-43", "source telegram:-101", "blocked telegram:-101"}
	if !slices.Equal(names, want) {
		t.Fatalf("checks %q", names)
	}
}

func TestHeartbeatStopsWhileACheckFails(t *testing.T) {
	b := newBench(t)
	var pings atomic.Int32
	heartbeat := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("heartbeat method %s", r.Method)
		}
		pings.Add(1)
	}))
	t.Cleanup(heartbeat.Close)
	failing := false
	m := &Monitor{Store: b.db, Alert: b.alert, Heartbeat: heartbeat.URL, Client: heartbeat.Client(), Checks: []Check{{"a", func(context.Context) error {
		if failing {
			return errDown
		}

		return nil
	}}}}
	for i, want := range []int32{1, 1, 2} {
		failing = i == 1
		if b.checkOnce(t, m); pings.Load() != want {
			t.Fatalf("step %d: %d pings, want %d", i, pings.Load(), want)
		}
	}
}

func TestChecksRunInParallelWithOwnTimeouts(t *testing.T) {
	var running, peak atomic.Int32
	checks := make([]Check, 20)
	for i := range checks {
		checks[i].Run = func(ctx context.Context) error {
			n := running.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			defer running.Add(-1)
			if i%5 == 0 { // hangs: only its own timeout stops it
				<-ctx.Done()

				return fmt.Errorf("check %d: %w", i, ctx.Err())
			}
			time.Sleep(10 * time.Millisecond)

			return nil
		}
	}

	for i, err := range runChecks(t.Context(), checks, 4, 100*time.Millisecond) {
		if hung := i%5 == 0; hung != (err != nil) || hung && !strings.HasPrefix(err.Error(), fmt.Sprintf("check %d:", i)) {
			t.Fatalf("check %d: %v", i, err)
		}
	}
	if n := peak.Load(); n > 4 || n < 2 {
		t.Fatalf("peak parallelism %d", n)
	}
}
