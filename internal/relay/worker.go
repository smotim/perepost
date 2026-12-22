package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

const (
	// maxCrashes is how many crashes in a row a post gets before it is skipped.
	maxCrashes = 3
	// firstPause and maxPause bound the growing pause of a destination that
	// does not take posts.
	firstPause = 15 * time.Second
	maxPause   = 5 * time.Minute
	// patience is how long a post waits for its attachment or its edit to go
	// through. A platform that is down is waited for without a limit, but one
	// broken file must not hold the channel forever.
	patience = time.Hour
	// probeTimeout is short: the other destinations wait for the probe too.
	probeTimeout = 10 * time.Second
)

// outcome is what became of a post at one destination.
type outcome struct {
	kind outcomeKind
	err  error
}

type outcomeKind int

const (
	delivered outcomeKind = iota
	postponed             // certainly not published; the destination pauses, the post waits
	rejected              // will never be published as it is
	unknown               // may have been published: never repeated automatically
)

// hold is a pause of one destination. Its posts keep their order in the queue
// while the other destinations of the source go on.
type hold struct {
	until    time.Time
	attempts int
	post     string    // the post that could not go through
	since    time.Time // when it failed for the first time
	told     bool      // the admin knows about the pause
}

// extend starts a pause, longer with every failure in a row.
func (h *hold) extend(atLeast time.Duration) time.Duration {
	pause := max(min(firstPause<<min(h.attempts, 10), maxPause), atLeast)
	h.attempts++
	h.until = time.Now().Add(pause)

	return pause
}

// worker processes the queue of one source.
type worker struct {
	*Relay
	src       *Source
	keys      []post.Key
	holds     map[post.Key]*hold
	warned    string // post whose incomplete parsing has been reported
	complaint string // the last alert about an edit, together with its text
}

// Run delivers the posts of one source in order until ctx is done or Stop is
// called, or until the queue is empty after intakeDone. A crash while handling
// a post stops the service, so the restart turns its in-flight publications
// into uncertain ones; after maxCrashes crashes in a row the post is skipped.
func (r *Relay) Run(ctx context.Context, src *Source, intakeDone <-chan struct{}) error {
	err := newWorker(r, src).run(ctx, intakeDone)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}

	return err
}

func newWorker(r *Relay, src *Source) *worker {
	return &worker{Relay: r, src: src, keys: src.destinations(), holds: map[post.Key]*hold{}}
}

func (w *worker) run(ctx context.Context, intakeDone <-chan struct{}) error {
	ticker := time.NewTicker(w.tick)
	defer ticker.Stop()
	for ctx.Err() == nil && !closed(w.stop) {
		draining := closed(intakeDone)
		ready := w.ready()
		p, err := w.store.Next(ctx, w.src.Key, time.Now(), w.keys, ready)
		if err != nil {
			return err
		}
		if p.Found() {
			if err := w.process(ctx, p, ready); err != nil {
				return err
			}

			continue
		}
		if draining {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-w.stop:
		case <-ticker.C:
		case <-intakeDone:
		}
	}

	return nil
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// ready lists the destinations that are not paused right now.
func (w *worker) ready() []post.Key {
	keys := make([]post.Key, 0, len(w.keys))
	for _, key := range w.keys {
		if h := w.holds[key]; h == nil || !time.Now().Before(h.until) {
			keys = append(keys, key)
		}
	}

	return keys
}

// process gives a post one attempt at every ready destination. The post leaves
// the queue once all destinations are settled.
func (w *worker) process(ctx context.Context, p store.Pending, ready []post.Key) error {
	if len(p.Payloads) == 0 { // an echo of our own copy
		return w.store.Complete(ctx, w.src.Key, p)
	}
	crashes, err := w.store.Crashes(ctx, w.src.Key, p.Key)
	if err != nil {
		return err
	}
	if crashes >= maxCrashes {
		return w.skip(ctx, p, crashes)
	}
	to, err := w.unfinished(ctx, p, ready)
	if err != nil {
		return err
	}
	if p.Removed {
		if to, err = w.forgo(ctx, p, to); err != nil {
			return err
		}
	}
	to = slices.DeleteFunc(to, func(dst *Destination) bool { return !w.resumed(ctx, dst, p) })
	if len(to) > 0 {
		outcomes, crash, err := w.handle(ctx, p, to)
		if crash != nil {
			return w.crashed(ctx, p, crash)
		}
		if err != nil {
			return err
		}
		for i, dst := range to {
			if err := w.settle(ctx, p, dst, outcomes[i]); err != nil {
				return err
			}
		}
	}
	if left, err := w.unfinished(ctx, p, w.keys); err != nil || len(left) > 0 {
		return err
	}

	return w.store.Complete(ctx, w.src.Key, p)
}

// unfinished returns those of the destinations the post still has to reach.
func (w *worker) unfinished(ctx context.Context, p store.Pending, among []post.Key) ([]*Destination, error) {
	left, err := w.store.Unfinished(ctx, w.src.Key, p.Key, among)
	if err != nil {
		return nil, err
	}
	var list []*Destination
	for _, dst := range w.src.To {
		if slices.Contains(left, dst.Key) {
			list = append(list, dst)
		}
	}

	return list, nil
}

// forgo settles a post, or an edit of it, that its author has removed while it
// waited. Where removals are repeated nobody has to see it any more. It returns
// the other destinations.
func (w *worker) forgo(ctx context.Context, p store.Pending, to []*Destination) ([]*Destination, error) {
	var left []*Destination
	for _, dst := range to {
		if !dst.Sync.Deletes {
			left = append(left, dst)

			continue
		}
		d := w.delivery(p, dst)
		slog.Info("оригинал уже удалён, отправлять нечего", "channel", w.src.Title, "to", dst.Title, "delivery", d.String())
		if err := d.Finish(ctx, store.Done); err != nil {
			return nil, err
		}
	}

	return left, nil
}

// names of deliveries are what the recovery commands take.
func names(deliveries []store.Delivery) []string {
	list := make([]string, len(deliveries))
	for i, d := range deliveries {
		list[i] = d.String()
	}

	return list
}

// bullets lays items out in a message to the admin.
func bullets(items []string) string { return "\n— " + strings.Join(items, "\n— ") }

// problem describes a delivery that needs the operator. An edit refused because
// of an incomplete copy waits for another one, so that one is named.
func problem(dst *Destination, d store.Delivery, err error) string {
	if copied, ok := errors.AsType[incompleteCopy](err); ok {
		d = copied.Delivery
	}

	return fmt.Sprintf("«%s» (%s): %v", dst.Title, d, err)
}

// probe asks whether the bot can publish to the channel right now.
func (w *worker) probe(ctx context.Context, dst *Destination) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	return w.src.Target.Check(ctx, dst.Channel)
}

// resumed probes a paused destination before the post is prepared for it
// again: its media would be uploaded in vain while the platform is down.
func (w *worker) resumed(ctx context.Context, dst *Destination, p store.Pending) bool {
	if w.holds[dst.Key] == nil {
		return true
	}
	if err := w.probe(ctx, dst); err != nil {
		w.pause(ctx, dst, p, err)
		w.holds[dst.Key].since = time.Now() // an outage does not use up the patience for the post

		return false
	}

	return true
}

func (w *worker) hold(dst *Destination) *hold {
	h := w.holds[dst.Key]
	if h == nil {
		h = &hold{}
		w.holds[dst.Key] = h
	}

	return h
}

func (w *worker) settle(ctx context.Context, p store.Pending, dst *Destination, o outcome) error {
	d := w.delivery(p, dst)
	switch o.kind {
	case postponed:
		w.pause(ctx, dst, p, o.err)

		return nil
	case unknown:
		// The journal already has it. The next post waits, and longer after
		// each such outcome: a platform that takes requests and answers with
		// errors would leave the whole queue in this state.
		w.hold(dst).extend(0)

		return w.store.Reported(ctx, d)
	case rejected:
		if err := d.Finish(ctx, store.Failed); err != nil {
			return err
		}
	case delivered:
		if err := d.Finish(ctx, store.Done); err != nil {
			return err
		}
	}
	h := w.holds[dst.Key]
	delete(w.holds, dst.Key)
	if h == nil || !h.told {
		return nil
	}
	slog.Info("пересылка возобновлена", "channel", w.src.Title, "to", dst.Title)

	return w.tell(ctx, fmt.Sprintf("пересылка в «%s» возобновлена", dst.Title))
}

func (w *worker) pause(ctx context.Context, dst *Destination, p store.Pending, err error) {
	if ctx.Err() != nil {
		return
	}
	h := w.hold(dst)
	if h.post != p.Key {
		h.post, h.since = p.Key, time.Now()
	}
	pause := h.extend(post.Delay(err))
	slog.Warn("пересылка приостановлена, посты ждут в очереди", "channel", w.src.Title, "to", dst.Title, "post", p.Key, "pause", pause, "err", err)
	if !h.told {
		h.told = w.alert(ctx, fmt.Sprintf("пересылка в «%s» приостановлена, посты ждут в очереди и уйдут сами: %v", dst.Title, err)) == nil
	}
}

// patient reports whether the post may keep waiting at this destination.
func (w *worker) patient(dst *Destination, p store.Pending) bool {
	h := w.holds[dst.Key]

	return h == nil || h.post != p.Key || time.Since(h.since) < patience
}

func (w *worker) delivery(p store.Pending, dst *Destination) store.Delivery {
	return store.Delivery{Store: w.store, Source: w.src.Key, Post: p.Key, Root: p.Root, Destination: dst.Key}
}

// crash is a panic caught while handling a post, with the stack it came from.
type crash struct {
	value any
	stack []byte
}

func (w *worker) handle(ctx context.Context, p store.Pending, to []*Destination) (outcomes []outcome, c *crash, err error) {
	defer func() {
		if v := recover(); v != nil {
			c = &crash{v, debug.Stack()}
		}
	}()
	if p.IsChange() {
		outcomes, err = w.change(ctx, p, to)
	} else {
		outcomes, err = w.forward(ctx, p, to)
	}

	return outcomes, nil, err
}

// crashed counts the crash and returns the error that stops the service.
func (w *worker) crashed(ctx context.Context, p store.Pending, c *crash) error {
	slog.Error("сбой при обработке поста", "channel", w.src.Key, "post", p.Key, "panic", c.value, "stack", string(c.stack))
	count, err := w.store.RecordCrash(ctx, w.src.Key, p.Key)
	if err != nil {
		return err
	}

	return fmt.Errorf("сбой при обработке поста %s из %s (%d из %d, затем пост будет пропущен): %v",
		p.Key, w.src.Key, count, maxCrashes, c.value)
}

func (w *worker) skip(ctx context.Context, p store.Pending, crashes int) error {
	left, err := w.unfinished(ctx, p, w.keys)
	if err != nil {
		return err
	}
	skipped := make([]store.Delivery, len(left))
	for i, dst := range left {
		skipped[i] = w.delivery(p, dst)
	}
	if len(skipped) > 0 {
		slog.Error("пост пропущен после повторных сбоев", "deliveries", names(skipped), "crashes", crashes)
		if err := w.tell(ctx, fmt.Sprintf("пост пропущен, его обработка падала %d раза подряд:%s", crashes, bullets(names(skipped)))); err != nil {
			return err
		}
	}
	for _, d := range skipped {
		if err := d.Finish(ctx, store.Failed); err != nil {
			return err
		}
	}

	return w.store.Complete(ctx, w.src.Key, p)
}

// judge turns the result of a delivery into an outcome. The error it returns is
// a broken storage or a shutdown: the post stays as it is.
func (w *worker) judge(ctx context.Context, dst *Destination, err error) (outcome, error) {
	if err == nil {
		return outcome{}, nil
	}
	if _, broken := errors.AsType[*store.Failure](err); broken {
		return outcome{}, err
	}
	if ctx.Err() != nil {
		return outcome{}, ctx.Err()
	}
	switch {
	case errors.Is(err, store.ErrUnknownOutcome):
		return outcome{kind: unknown, err: err}, nil
	case errors.Is(err, store.ErrPlanChanged):
		return outcome{kind: rejected, err: err}, nil
	case post.Temporary(err):
		return outcome{kind: postponed, err: err}, nil
	case errors.Is(err, post.ErrRejected):
		// Is it the message or the channel? A revoked token or lost rights
		// reject everything, and the posts must wait until that is fixed.
		if probeErr := w.probe(ctx, dst); probeErr != nil {
			return outcome{kind: postponed, err: probeErr}, nil
		}
	}

	return outcome{kind: rejected, err: err}, nil
}
