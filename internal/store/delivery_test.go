package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/smotim/perepost/internal/post"
)

func text(parts ...string) []post.Message {
	messages := make([]post.Message, len(parts))
	for i, part := range parts {
		messages[i] = post.Message{Text: part, Copies: []post.CopyKind{post.CopyText}}
	}

	return messages
}

// sender publishes a message under its own text as the id.
func sender(sent *[]string) func(context.Context, post.Message) ([]string, error) {
	return func(_ context.Context, m post.Message) ([]string, error) {
		*sent = append(*sent, m.Text)

		return []string{m.Text}, nil
	}
}

func mustNotSend(t *testing.T) func(context.Context, post.Message) ([]string, error) {
	return func(context.Context, post.Message) ([]string, error) {
		t.Error("nothing may be published")

		return nil, errors.New("unexpected send")
	}
}

func TestRestartPreservesQueueAndDoesNotRepublishAnUnknownOutcome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	db := open(t, path)
	key := "message:8"
	enqueue(t, db, tgChannel, "8", key, "original")
	d := Delivery{Store: db, Source: tgChannel, Post: key, Destination: maxChannel}
	if err := d.set(t.Context(), sending, nil, nil); err != nil {
		t.Fatal(err)
	}
	enqueue(t, db, maxChannel, "mid.echo", "message:mid.echo", "echo")
	db.Close() // emulate a process crash after the POST and before its response

	db = open(t, path)
	if p := next(t, db, tgChannel, maxChannel, maxSecond); len(p.Payloads) != 1 || string(p.Payloads[0]) != "original" {
		t.Fatalf("source post not restored: %+v", p)
	}
	// The admin has not heard of it: the process died before it could tell.
	d.Store = db
	expectUnreported(t, db, Uncertain, d)
	if err := db.Reported(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	expectUnreported(t, db, Uncertain)
	if err := d.Send(t.Context(), text("original"), mustNotSend(t)); err != nil {
		t.Fatal(err)
	}
	if p := next(t, db, maxChannel, tgChannel); p.Found() {
		t.Fatalf("an unresolved destination can still echo: %+v", p)
	}
	if err := db.Blocked(t.Context(), maxChannel); err == nil {
		t.Fatal("the blocked source must be reported")
	}
	if err := db.Blocked(t.Context(), maxSecond); err != nil {
		t.Fatalf("another channel: %v", err)
	}
	if err := db.Resolve(t.Context(), tgChannel.String(), key, maxChannel.String(), []string{"mid.echo"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Blocked(t.Context(), maxChannel); err != nil {
		t.Fatal(err)
	}
	if p := next(t, db, maxChannel, tgChannel); !p.Found() || len(p.Payloads) != 0 {
		t.Fatalf("echo should be discarded after resolution: %+v", p)
	}
}

func TestInterruptedMultipartDeliveryResumesAfterRestart(t *testing.T) {
	album := []post.CopyKind{post.CopyCaption, post.CopyMedia}
	for _, first := range [][]string{{"one"}, {"photo", "video"}} {
		t.Run(strings.Join(first, "-"), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			path := filepath.Join(t.TempDir(), "queue.sqlite")
			messages := []post.Message{{Copies: album[:len(first)]}, {Text: "tail", Copies: album[:1]}}
			var sent []string
			send := func(_ context.Context, m post.Message) ([]string, error) {
				ids := first
				if m.Text == "tail" {
					ids = []string{"tail"}
				}
				sent = append(sent, ids...)
				cancel()

				return ids, nil
			}
			db := open(t, path)
			d := Delivery{Store: db, Source: maxChannel, Post: "message:original", Destination: tgChannel}
			if err := d.Send(ctx, messages, send); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted delivery: %v", err)
			}
			db.Close()
			d.Store = open(t, path)
			if err := d.Send(t.Context(), messages, send); err != nil {
				t.Fatal(err)
			}
			if want := append(slices.Clone(first), "tail"); !slices.Equal(sent, want) {
				t.Fatalf("published %v, want each part once: %v", sent, want)
			}
		})
	}
}

func TestUnknownOutcomeIsNeverRepeated(t *testing.T) {
	db := testStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	err := d.Send(ctx, text("post"), func(context.Context, post.Message) ([]string, error) {
		cancel() // the request may already have reached the platform

		return nil, context.Canceled
	})
	if !errors.Is(err, ErrUnknownOutcome) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	expectUnreported(t, db, Uncertain, d)
	finish(t, d, Done)
	if err := d.Send(t.Context(), text("post"), mustNotSend(t)); err != nil {
		t.Fatal(err)
	}
	expectUnreported(t, db, Uncertain, d) // the final state is not overwritten
}

func TestRejectedPublicationCanBeRepeated(t *testing.T) {
	d := Delivery{Store: testStore(t), Source: tgChannel, Post: "message:8", Destination: maxChannel}
	err := d.Send(t.Context(), text("post"), func(context.Context, post.Message) ([]string, error) {
		return nil, post.Unsent(errors.New("connection refused"))
	})
	if !errors.Is(err, post.ErrRejected) || errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("expected a known rejection: %v", err)
	}
	var sent []string
	if err := d.Send(t.Context(), text("post"), sender(&sent)); err != nil || len(sent) != 1 {
		t.Fatalf("known non-publication must be repeatable: sent=%v, err=%v", sent, err)
	}
}

func TestResumeRejectsChangedPublicationPlan(t *testing.T) {
	photo := post.Upload{Kind: post.Image, SourceID: "other"}
	for name, changed := range map[string][]post.Message{
		"text":       text("changed", "tail"),
		"media":      {{Text: "original", Media: []post.Upload{photo}}, {Text: "tail"}},
		"boundaries": text("orig", "inal", "tail"),
	} {
		t.Run(name, func(t *testing.T) {
			d := Delivery{Store: testStore(t), Source: tgChannel, Post: "message:8", Destination: maxChannel}
			plan := text("original", "tail")
			if err := d.Plan(t.Context(), plan, false); err != nil {
				t.Fatal(err)
			}
			if err := d.set(t.Context(), partial, []string{"one"}, plan[0].Copies); err != nil {
				t.Fatal(err)
			}
			if err := d.Plan(t.Context(), plan, false); err != nil {
				t.Fatalf("the same plan can go on: %v", err)
			}
			if err := d.Plan(t.Context(), changed, false); !errors.Is(err, ErrPlanChanged) {
				t.Fatalf("a different plan must not reuse the saved prefix: %v", err)
			}
		})
	}
}

func TestUploadTokensDoNotChangeThePlan(t *testing.T) {
	d := Delivery{Store: testStore(t), Source: tgChannel, Post: "message:8", Destination: maxChannel}
	plan := func(token string) []post.Message {
		return []post.Message{{Media: []post.Upload{{Kind: post.Image, SourceID: "photo", Token: token}}, Copies: []post.CopyKind{post.CopyCaption}}}
	}
	if err := d.Plan(t.Context(), plan("first upload"), false); err != nil {
		t.Fatal(err)
	}
	if err := d.set(t.Context(), partial, []string{"one"}, plan("")[0].Copies); err != nil {
		t.Fatal(err)
	}
	if err := d.Plan(t.Context(), plan("second upload"), false); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyPartialWithoutPlanIsNotResumedBlindly(t *testing.T) {
	d := Delivery{Store: testStore(t), Source: tgChannel, Post: "message:8", Destination: maxChannel}
	if err := d.set(t.Context(), partial, []string{"one"}, []post.CopyKind{post.CopyText}); err != nil {
		t.Fatal(err)
	}
	if err := d.Plan(t.Context(), text("original"), false); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("legacy partial has no evidence that the plan is still the same: %v", err)
	}
}

func TestUnpublishedDeliveryCanUpdateItsPlan(t *testing.T) {
	for _, state := range []State{untouched, partial} {
		t.Run("state="+string(state), func(t *testing.T) {
			d := Delivery{Store: testStore(t), Source: tgChannel, Post: "message:8", Destination: maxChannel}
			if err := d.Plan(t.Context(), text("fallback"), true); err != nil {
				t.Fatal(err)
			}
			if state != untouched {
				if err := d.set(t.Context(), state, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if linked, err := d.Linked(t.Context()); err != nil || !linked {
				t.Fatalf("linked=%t, %v", linked, err)
			}
			if err := d.Plan(t.Context(), text("original"), false); err != nil {
				t.Fatalf("a plan with no published parts can safely change: %v", err)
			}
			if linked, err := d.Linked(t.Context()); err != nil || linked {
				t.Fatalf("linked=%t, %v", linked, err)
			}
		})
	}
}

// The destinations can have different limits and lose different attachments.
func TestEveryDestinationHasAPlanOfItsOwn(t *testing.T) {
	db := testStore(t)
	for range 2 { // the second time the published parts must match
		for _, dst := range []post.Key{maxChannel, maxSecond} {
			d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: dst}
			plan, linked := text(dst.String(), "tail"), dst == maxSecond
			if err := d.Plan(t.Context(), plan, linked); err != nil {
				t.Fatal(err)
			}
			if got, err := d.Linked(t.Context()); err != nil || got != linked {
				t.Fatalf("%s: linked=%t, %v", dst, got, err)
			}
			if err := d.set(t.Context(), partial, []string{"copy"}, plan[0].Copies); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestResumeDoesNotSplitAnAlreadyPublishedGroup(t *testing.T) {
	d := Delivery{Store: testStore(t), Source: maxChannel, Post: "message:8", Destination: tgChannel}
	if err := d.set(t.Context(), partial, []string{"photo"}, []post.CopyKind{post.CopyCaption}); err != nil {
		t.Fatal(err)
	}
	album := []post.Message{{Copies: []post.CopyKind{post.CopyCaption, post.CopyMedia}}}
	if err := d.Send(t.Context(), album, mustNotSend(t)); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("changed group: %v", err)
	}
}

func TestManualResolutionPreservesKnownCopiesAndRecordsManualIDs(t *testing.T) {
	for _, state := range []State{partial, Uncertain, Failed} {
		t.Run(string(state), func(t *testing.T) {
			db := testStore(t)
			d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
			if err := d.set(t.Context(), state, []string{"known"}, []post.CopyKind{post.CopyCaption}); err != nil {
				t.Fatal(err)
			}
			if err := db.Resolve(t.Context(), tgChannel.String(), d.Post, maxChannel.String(), []string{"known", "manual"}); err != nil {
				t.Fatal(err)
			}
			if copies, err := d.Copies(t.Context()); err != nil || !slices.Equal(copies, []post.Copy{{ID: "known", Kind: post.CopyCaption}}) {
				t.Fatalf("known copies changed: %v, %v", copies, err)
			}
			if count := scan[int](t, db, `SELECT count(*) FROM published WHERE channel = ? AND mid IN ('known', 'manual')`, maxChannel.String()); count != 2 {
				t.Fatalf("echo identities: %d", count)
			}
			expectUnreported(t, db, Failed) // who has closed it knows about it
			if err := d.Send(t.Context(), text("post"), mustNotSend(t)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Telegram numbers the messages of every channel alike.
func TestCopiesAreMarkedAndForgottenOneByOne(t *testing.T) {
	db := testStore(t)
	here := Delivery{Store: db, Source: maxChannel, Post: "message:8", Destination: tgChannel}
	there := here
	there.Destination = tgSecond
	expect := func(d Delivery, want ...post.Copy) {
		t.Helper()
		if copies, err := d.Copies(t.Context()); err != nil || !slices.Equal(copies, want) {
			t.Fatalf("copies in %s: %+v, want %+v, %v", d.Destination, copies, want, err)
		}
	}
	for _, d := range []Delivery{here, there} {
		if err := d.set(t.Context(), Done, []string{"1", "2"}, []post.CopyKind{post.CopyText, post.CopyText}); err != nil {
			t.Fatal(err)
		}
	}
	first, second := post.Copy{ID: "1", Kind: post.CopyText}, post.Copy{ID: "2", Kind: post.CopyText}
	leaving := func(c post.Copy) post.Copy { c.Leaving = true; return c }

	for _, step := range []struct {
		do   func() error
		want []post.Copy
	}{
		{func() error { return here.MarkLeaving(t.Context(), second, true) }, []post.Copy{first, leaving(second)}},
		{func() error { return here.MarkLeaving(t.Context(), first, true) }, []post.Copy{leaving(first), leaving(second)}},
		{func() error { return here.MarkLeaving(t.Context(), second, false) }, []post.Copy{leaving(first), second}},
		{func() error { return here.Forget(t.Context(), first) }, []post.Copy{second}},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		expect(here, step.want...)
		expect(there, first, second)
	}
}

func TestFinishedDeliveryCannotBeResolvedOrRedelivered(t *testing.T) {
	db := testStore(t)
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	if err := d.set(t.Context(), Done, []string{"known"}, []post.CopyKind{post.CopyText}); err != nil {
		t.Fatal(err)
	}
	if err := db.Resolve(t.Context(), tgChannel.String(), d.Post, maxChannel.String(), []string{"manual"}); err == nil {
		t.Fatal("finished delivery cannot be resolved again")
	}
	if err := db.Redeliver(t.Context(), tgChannel.String(), d.Post, maxChannel.String()); err == nil {
		t.Fatal("finished delivery cannot be sent again")
	}
	if state := scan[string](t, db, `SELECT state FROM deliveries`); state != "done" {
		t.Fatalf("finished delivery changed: %q", state)
	}
	if count := scan[int](t, db, `SELECT count(*) FROM published WHERE mid = 'manual'`); count != 0 {
		t.Fatal("rejected resolution wrote an identity")
	}
}

// The neighbours of a delivery differ from it in one part of the key: another
// channel numbers its messages alike, the next post goes the same way, the same
// post goes to another destination.
func TestCommandsLeaveTheNeighboursAlone(t *testing.T) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		run  func(Delivery) error
		want []string // the rows that change
	}{
		"report": {
			func(d Delivery) error { return d.Store.Reported(ctx, d) },
			[]string{"telegram:-100 message:1 max:-42 failed"},
		},
		"withdraw": {
			func(d Delivery) error { return d.Withdraw(ctx) },
			[]string{"telegram:-100 change:1:refused max:-42 done news", "telegram:-100 message:1 max:-42 done news"},
		},
		"resolve": {
			func(d Delivery) error {
				return d.Store.Resolve(ctx, d.Source.String(), d.Post, d.Destination.String(), []string{"id"})
			},
			[]string{"telegram:-100 message:1 max:-42 failed by hand"},
		},
		"redeliver": {
			func(d Delivery) error {
				return d.Store.Redeliver(ctx, d.Source.String(), d.Post, d.Destination.String())
			},
			[]string{
				"telegram:-100 change:1:refused contents of telegram:-100",
				"telegram:-100 change:1:refused max:-42 partial news",
				"telegram:-100 has crashed on change:2:applied change:2:refused change:2:unknown message:2",
				"telegram:-100 message:1 contents of telegram:-100",
				"telegram:-100 message:1 max:-42 partial news",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := testStore(t)
			rows := func() []string {
				t.Helper()
				return strings.Split(scan[string](t, db, `SELECT group_concat(line, char(10)) FROM (
					SELECT concat_ws(' ', source, post, destination, state, iif(reported, NULL, 'news'), iif(manual, 'by hand', NULL)) AS line FROM deliveries
					UNION ALL
					SELECT concat_ws(' ', source, post, CAST(payload AS TEXT)) FROM inbox WHERE payload IS NOT NULL
					UNION ALL
					SELECT source || ' has crashed on ' || group_concat(post, ' ' ORDER BY post) FROM failures GROUP BY source
				)`), "\n")
			}
			for _, source := range []post.Key{tgChannel, tgSecond} {
				for _, number := range []string{"1", "2"} {
					for edit, state := range map[string]State{"": Failed, "refused": Failed, "applied": Done, "unknown": Uncertain} {
						d := Delivery{Store: db, Source: source, Post: "message:" + number}
						if edit != "" {
							d.Root, d.Post = d.Post, "change:"+number+":"+edit
						}
						enqueue(t, db, source, d.Post, d.Post, "contents of "+source.String())
						for _, d.Destination = range []post.Key{maxChannel, maxSecond} {
							if err := d.set(ctx, state, nil, nil); err != nil {
								t.Fatal(err)
							}
						}
						complete(t, db, source, next(t, db, source, maxChannel, maxSecond))
						if _, err := db.RecordCrash(ctx, source, d.Post); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			before := rows()
			if err := tc.run(Delivery{Store: db, Source: tgChannel, Post: "message:1", Destination: maxChannel}); err != nil {
				t.Fatal(err)
			}
			changed := slices.DeleteFunc(rows(), func(row string) bool { return slices.Contains(before, row) })
			if slices.Sort(changed); !slices.Equal(changed, tc.want) {
				t.Fatalf("changed %q, want %q", changed, tc.want)
			}
		})
	}
}

func TestRedeliverReturnsThePostForOneDestinationOnly(t *testing.T) {
	db := testStore(t)
	enqueue(t, db, tgChannel, "8", "message:8", "contents")
	parts := text("one", "two")
	failed := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	var sent []string
	err := failed.Send(t.Context(), parts, func(ctx context.Context, m post.Message) ([]string, error) {
		if m.Text == "two" {
			return nil, errors.New("response lost")
		}

		return sender(&sent)(ctx, m)
	})
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatal(err)
	}
	if err := (Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxSecond}).Finish(t.Context(), Done); err != nil {
		t.Fatal(err)
	}
	complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel, maxSecond))
	if p := next(t, db, tgChannel, maxChannel, maxSecond); p.Found() {
		t.Fatalf("the post should have left the queue: %+v", p)
	}

	if err := db.Redeliver(t.Context(), tgChannel.String(), "message:8", maxChannel.String()); err != nil {
		t.Fatal(err)
	}
	p := next(t, db, tgChannel, maxChannel, maxSecond)
	if len(p.Payloads) != 1 || string(p.Payloads[0]) != "contents" {
		t.Fatalf("contents not restored: %+v", p)
	}
	if left, err := db.Unfinished(t.Context(), tgChannel, p.Key, []post.Key{maxChannel, maxSecond}); err != nil || !slices.Equal(left, []post.Key{maxChannel}) {
		t.Fatalf("unfinished %v, %v", left, err)
	}
	if err := failed.Send(t.Context(), parts, sender(&sent)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, []string{"one", "two"}) {
		t.Fatalf("the known part must not be repeated: %v", sent)
	}
}

func TestRedeliverBringsBackTheEditsRefusedInTheMeantime(t *testing.T) {
	db := testStore(t)
	enqueue(t, db, tgChannel, "8", "message:8", "post")
	original := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	settle := func(d Delivery, state State) {
		t.Helper()
		if err := d.Finish(t.Context(), state); err != nil {
			t.Fatal(err)
		}
		complete(t, db, tgChannel, next(t, db, tgChannel, maxChannel))
	}
	settle(original, Failed)
	edits := make([]Delivery, 3)
	for i, state := range []State{Done, Failed, Failed} {
		if err := db.EnqueueChange(t.Context(), tgChannel, Change{Mid: "8", At: int64(i), Message: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		p := next(t, db, tgChannel, maxChannel)
		if p.Change == nil || p.Change.At != int64(i) || p.Root != original.Post || !strings.HasPrefix(p.Key, "change:8:") {
			t.Fatalf("change %d: %+v", i, p)
		}
		edits[i] = Delivery{Store: db, Source: tgChannel, Post: p.Key, Root: p.Root, Destination: maxChannel}
		settle(edits[i], state)
	}
	// The operator has made the last one by hand.
	if err := db.Resolve(t.Context(), tgChannel.String(), edits[2].Post, maxChannel.String(), []string{"manual"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Redeliver(t.Context(), tgChannel.String(), original.Post, maxChannel.String()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []Delivery{original, edits[1]} {
		if p := next(t, db, tgChannel, maxChannel); p.Key != want.Post {
			t.Fatalf("got %q, want %q", p.Key, want.Post)
		}
		settle(want, Done)
	}
	if p := next(t, db, tgChannel, maxChannel); p.Found() {
		t.Fatalf("returned too much: %+v", p)
	}
}

func TestRedeliverRefusesAPostWithoutContents(t *testing.T) {
	db := testStore(t)
	d := Delivery{Store: db, Source: tgChannel, Post: "message:8", Destination: maxChannel}
	finish(t, d, Failed)
	if err := db.Enqueue(t.Context(), tgChannel, "8", d.Post, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	enqueue(t, db, tgChannel, "9", "message:9", "the next post")
	if err := db.Redeliver(t.Context(), tgChannel.String(), d.Post, maxChannel.String()); err == nil || !strings.Contains(err.Error(), "не сохранилось") {
		t.Fatalf("got %v", err)
	}
	if state := scan[string](t, db, `SELECT state FROM deliveries`); state != "failed" {
		t.Fatalf("a refused command changed the state: %q", state)
	}
}

func TestGapNamesTheDeliveryToRepeat(t *testing.T) {
	const original, change = "message:8", "change:8:1"
	for _, tc := range []struct {
		name            string
		post, edit      State    // of the original and its edit
		closed          []string // with these ids by the operator; nil: not closed
		want            string   // empty: the copy is fine
		unknown, manual bool
	}{
		{name: "historical"},
		{name: "complete", post: Done, edit: Done},
		{name: "refused edit", post: Done, edit: Failed},
		{name: "failed", post: Failed, want: original},
		{name: "unknown", post: Uncertain, want: original, unknown: true},
		{name: "unknown tail of an edit", post: Done, edit: Uncertain, want: change, unknown: true},
		{name: "unknown tail of a failed post", post: Failed, edit: Uncertain, want: change, unknown: true},
		{name: "completed by hand", post: Uncertain, closed: []string{"manual"}, want: original, unknown: true, manual: true},
		{name: "given up", post: Uncertain, closed: []string{}, want: original},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testStore(t)
			root := Delivery{Store: db, Source: tgChannel, Post: original, Destination: maxChannel}
			edit := Delivery{Store: db, Source: tgChannel, Post: change, Root: original, Destination: maxChannel}
			neighbour := Delivery{Store: db, Source: tgChannel, Post: original, Destination: maxSecond}
			foreign := Delivery{Store: db, Source: tgSecond, Post: original, Destination: maxChannel}
			for d, state := range map[Delivery]State{root: tc.post, edit: tc.edit, neighbour: Uncertain, foreign: Uncertain} {
				if state == untouched {
					continue
				}
				if err := d.set(t.Context(), state, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.closed != nil {
				if err := db.Resolve(t.Context(), tgChannel.String(), original, maxChannel.String(), tc.closed); err != nil {
					t.Fatal(err)
				}
			}
			for _, d := range []Delivery{root, edit} {
				gap, err := d.Gap(t.Context(), true)
				if err != nil {
					t.Fatal(err)
				}
				if gap == nil {
					gap = &Gap{}
				}
				if gap.Post != tc.want || gap.Unknown != tc.unknown || gap.Manual != tc.manual {
					t.Fatalf("got %+v", gap)
				}
			}
		})
	}
}

// Version 0.3 did not save which post an edit belonged to. If its outcome is
// unknown, the part a new edit is going to add may be in the channel already.
func TestGapSuspectsTheEditsOfOlderVersions(t *testing.T) {
	db := testStore(t)
	d := Delivery{Store: db, Source: tgChannel, Post: "change:8:1", Root: "message:8", Destination: maxChannel}
	old := Delivery{Store: db, Source: tgChannel, Post: "change:old", Destination: maxChannel}
	for _, unknown := range []Delivery{
		{Store: db, Source: tgChannel, Post: "message:9", Destination: maxChannel}, // these two are about another post
		{Store: db, Source: tgChannel, Post: "change:9:1", Root: "message:9", Destination: maxChannel},
		old,
	} {
		if err := unknown.set(t.Context(), Uncertain, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if gap, err := d.Gap(t.Context(), false); err != nil || gap != nil {
		t.Fatalf("an edit that adds nothing cannot repeat anything: %+v, %v", gap, err)
	}
	if gap, err := d.Gap(t.Context(), true); err != nil || gap == nil || gap.Delivery != old || !gap.Unknown {
		t.Fatalf("got %+v, %v", gap, err)
	}
	if err := db.Resolve(t.Context(), tgChannel.String(), old.Post, maxChannel.String(), nil); err != nil {
		t.Fatal(err)
	}
	if gap, err := d.Gap(t.Context(), true); err != nil || gap != nil {
		t.Fatalf("the operator has checked it: %+v, %v", gap, err)
	}
}
