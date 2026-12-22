package relay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

var (
	errNoTextLeft = post.Final(errors.New("в копии только текст, а в посте его не осталось: исправьте копию вручную"))
	errPartsLeft  = post.Final(errors.New("известные части копии удалены, но в канале могли остаться другие: проверьте его"))
)

// incompleteCopy refuses an edit: laid over such a copy it would mix two
// revisions or repeat a part that is already there.
type incompleteCopy struct{ *store.Gap }

func (e incompleteCopy) Error() string {
	switch {
	case e.Manual:
		return "доставку закрыли вручную, и какие части есть в канале, бот не знает. Правка не применена, исправьте копию сами"
	case e.Unknown:
		return "неизвестно, вышла ли копия целиком, поэтому правка не применена. Проверьте канал. Если чего-то не хватает, " +
			"повторите отправку командой -redeliver, и правка применится следом. Если всё на месте, исправьте копию вручную"
	default:
		return "копия вышла не целиком, поэтому правка не применена. " +
			"Повторите отправку командой -redeliver, и правка применится следом, либо исправьте копию вручную"
	}
}

// complete refuses to edit the copy of a post that has not come out in full.
// adding tells that the edit is going to add a part.
func complete(ctx context.Context, d store.Delivery, adding bool) error {
	gap, err := d.Gap(ctx, adding)
	if err == nil && gap != nil {
		err = post.Final(incompleteCopy{gap})
	}

	return err
}

// change applies an edit or a removal of the original to its copies. The
// outcomes match the destinations.
func (w *worker) change(ctx context.Context, p store.Pending, to []*Destination) ([]outcome, error) {
	outcomes := make([]outcome, len(to))
	if p.Change == nil {
		slog.Error("не удалось разобрать правку или удаление", "channel", w.src.Title, "post", p.Key)

		return outcomes, nil
	}
	var err error
	if p.Change, err = w.store.Latest(ctx, w.src.Key, *p.Change); err != nil || p.Change == nil {
		return outcomes, err
	}
	failed := "правка поста %s не перенесена:%s"
	removed := p.Change.Kind == store.ChangeRemoved
	var content post.Content
	var known bool
	var readErr error
	if removed {
		failed = "удаление поста %s не перенесено:%s"
	} else {
		content, known, readErr = w.revised(ctx, p)
	}
	var problems []string
	for i, dst := range to {
		d := w.delivery(p, dst)
		var err error
		switch {
		case removed && dst.Sync.Deletes:
			err = w.remove(ctx, d)
		case removed || !dst.Sync.Edits:
			continue
		case readErr != nil:
			err = readErr
		case !known: // it has no copy, but an album may be still to come
			err = complete(ctx, d, false)
		default:
			err = w.edit(ctx, d, content)
		}
		if outcomes[i], err = w.judgeChange(ctx, p, dst, err); err != nil {
			return nil, err
		}
		if kind := outcomes[i].kind; kind == rejected || kind == unknown {
			slog.Warn("не удалось синхронизировать пост", "channel", w.src.Title, "post", p.Root, "to", dst.Title, "delivery", d.String(), "err", outcomes[i].err)
			problems = append(problems, problem(dst, d, outcomes[i].err))
		}
	}
	if len(problems) == 0 {
		return outcomes, nil
	}
	alert := fmt.Sprintf(failed, cmp.Or(content.Ref, p.Root), bullets(problems))
	// Edits that have waited together all bring the latest text and fail alike.
	if complaint := alert + string(p.Change.Message); complaint != w.complaint {
		if err := w.tell(ctx, alert); err != nil {
			return nil, err
		}
		w.complaint = complaint
	}

	return outcomes, nil
}

// revised reads the edited post. An edit that cannot be read completely must
// not overwrite the published text. A part of an album perepost has never seen
// is not known.
func (w *worker) revised(ctx context.Context, p store.Pending) (content post.Content, known bool, err error) {
	read := func(payloads [][]byte) error {
		content, known, err = w.src.Origin.Parse(w.src.Channel, payloads)
		if err != nil {
			err = post.Final(fmt.Errorf("правка разобрана не полностью: %w", err))
		}

		return err
	}
	if read([][]byte{p.Change.Message}) != nil || !p.Change.InAlbum() {
		return content, known, err
	}
	album, err := w.store.ReviseAlbum(ctx, w.src.Key, p.Root, *p.Change)
	if err != nil || len(album) == 0 {
		return content, false, err
	}
	err = read(album)

	return content, known, err
}

// judgeChange lets edits and removals be repeated even after a lost response:
// applying them twice changes nothing.
func (w *worker) judgeChange(ctx context.Context, p store.Pending, dst *Destination, err error) (outcome, error) {
	o, fatal := w.judge(ctx, dst, err)
	if o.kind == rejected && !post.IsFinal(err) && w.patient(dst, p) {
		o.kind = postponed
	}

	return o, fatal
}

// edit lays the new text over the copy: the caption and the texts in place,
// then the missing parts are added or the extra ones removed.
func (w *worker) edit(ctx context.Context, d store.Delivery, content post.Content) error {
	copies, err := d.Copies(ctx)
	if err != nil {
		return err
	}
	if len(copies) == 0 {
		return complete(ctx, d, false) // do not turn a historical edit into a new post
	}
	linked, err := d.Linked(ctx)
	if err != nil {
		return err
	}
	text := content.Text.Clone()
	if content.Lost || linked {
		text.Append(content.Link)
	}
	var captioned *post.Copy
	var existing []post.Copy
	for _, c := range copies {
		switch c.Kind {
		case post.CopyText:
			existing = append(existing, c)
		case post.CopyCaption:
			captioned = &c
		}
	}
	target := w.src.Target
	caption, desired := target.Revise(text, captioned != nil, content.Preview)
	if err := complete(ctx, d, len(desired) > len(existing)); err != nil {
		return err
	}
	if len(desired) == 0 && len(existing) == len(copies) {
		return errNoTextLeft
	}
	if captioned != nil {
		if err := target.Edit(ctx, d.Destination, *captioned, caption); err != nil {
			return skipMissing(err)
		}
	}
	for i := range min(len(existing), len(desired)) {
		gone, err := w.lay(ctx, d, existing[i], desired[i])
		if err != nil {
			return skipMissing(err)
		}
		if gone {
			return w.edit(ctx, d, content) // the parts after it take its place
		}
	}
	if len(existing) > len(desired) {
		return w.erase(ctx, d, existing[len(desired):])
	}

	return d.Send(ctx, desired[len(existing):], func(ctx context.Context, m post.Message) ([]string, error) {
		return target.Send(ctx, d.Destination, m)
	})
}

// lay puts a new text in place of a copied part. gone tells that an earlier edit
// has deleted this part without getting to know it: now it is forgotten.
func (w *worker) lay(ctx context.Context, d store.Delivery, c post.Copy, m post.Message) (gone bool, err error) {
	err = w.src.Target.Edit(ctx, d.Destination, c, m)
	switch {
	case c.Leaving && err == nil:
		return false, d.MarkLeaving(ctx, c, false)
	case c.Leaving && errors.Is(err, post.ErrCopyMissing):
		return true, d.Forget(ctx, c)
	}

	return false, err
}

// skipMissing keeps the position of a missing part in the saved copy and skips
// the destination. Forgetting it or appending a longer revision would resurrect
// a post (or part) the channel's administrator removed.
func skipMissing(err error) error {
	if errors.Is(err, post.ErrCopyMissing) {
		return nil
	}

	return err
}

// remove deletes the copy of a removed original.
func (w *worker) remove(ctx context.Context, d store.Delivery) error {
	copies, err := d.Copies(ctx)
	if err != nil {
		return err
	}
	if err := w.erase(ctx, d, copies); err != nil {
		return err
	}
	gap, err := d.Gap(ctx, false)
	if err != nil {
		return err
	}
	if gap != nil && gap.Unknown {
		return errPartsLeft
	}

	return d.Withdraw(ctx)
}

func (w *worker) erase(ctx context.Context, d store.Delivery, copies []post.Copy) error {
	var problems []error
	for _, c := range copies {
		if err := d.MarkLeaving(ctx, c, true); err != nil {
			return err
		}
		if err := w.src.Target.Delete(ctx, d.Destination, c); err != nil {
			problems = append(problems, err)

			continue
		}
		if err := d.Forget(ctx, c); err != nil {
			return err
		}
	}

	return errors.Join(problems...)
}
