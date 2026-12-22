package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/smotim/perepost/internal/post"
	"github.com/smotim/perepost/internal/store"
)

// errNothingLeft is about a poll in a private channel, or a post there whose
// only attachment did not make it.
var errNothingLeft = errors.New("переносить нечего: текста и подходящих вложений нет, публичной ссылки на пост тоже нет")

// draft is a post being prepared for one destination.
type draft struct {
	dst     *Destination
	uploads []post.Upload
	lost    bool     // an attachment did not make it: readers get a link to the original
	waiting *outcome // the attachment may still make it later
}

// forward publishes a new post. The outcomes match the destinations.
func (w *worker) forward(ctx context.Context, p store.Pending, to []*Destination) ([]outcome, error) {
	outcomes := make([]outcome, len(to))
	if p.IsAlbum() {
		payloads, err := w.store.FreezeAlbum(ctx, w.src.Key, p.Key, p.Payloads)
		if err != nil {
			return nil, err
		}
		p.Payloads = payloads
	}
	content, ok, parseErr := w.src.Origin.Parse(w.src.Channel, p.Payloads)
	if parseErr != nil {
		if err := w.reportParsing(ctx, p, ok, parseErr); err != nil {
			return nil, err
		}
	}
	log := slog.With("channel", w.src.Title, "post", p.Key)
	if !ok || content.Empty() {
		log.Debug("пересылать нечего")

		return outcomes, nil
	}
	if len(content.Media) > 0 && w.src.Target.HoldsFiles() {
		select {
		case w.disk <- struct{}{}:
			defer func() { <-w.disk }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	drafts := make([]*draft, len(to))
	for i, dst := range to {
		drafts[i] = &draft{dst: dst}
	}
	problems, release := w.prepare(ctx, p, content, drafts)
	defer release()
	for i, dr := range drafts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if dr.waiting != nil {
			outcomes[i] = *dr.waiting

			continue
		}
		result, err := w.publish(ctx, p, content, dr)
		if err != nil {
			return nil, err
		}
		outcomes[i] = result
		switch result.kind {
		case delivered:
			log.Info("переслано", "to", dr.dst.Title)
		case rejected, unknown:
			d := w.delivery(p, dr.dst)
			log.Error("не отправлено", "to", dr.dst.Title, "delivery", d.String(), "err", result.err)
			problems = append(problems, problem(dr.dst, d, result.err))
		}
	}
	// A post that will be tried again reports its problems with that attempt.
	if len(problems) > 0 && !allPostponed(outcomes) {
		if err := w.tell(ctx, fmt.Sprintf("ошибки при переносе поста %s:%s", content.Ref, bullets(problems))); err != nil {
			return nil, err
		}
	}

	return outcomes, nil
}

func allPostponed(outcomes []outcome) bool {
	for _, o := range outcomes {
		if o.kind != postponed {
			return false
		}
	}

	return true
}

// prepare downloads every attachment once and uploads it for each destination.
// Files are removed right after the upload, or by release when the target needs
// them inside the message.
func (w *worker) prepare(ctx context.Context, p store.Pending, content post.Content, drafts []*draft) (problems []string, release func()) {
	var held []post.Attached
	remove := func(f post.Attached) {
		if err := f.Remove(); err != nil {
			slog.Warn("не удалось удалить скачанный файл", "err", err)
		}
	}
	release = func() {
		for _, f := range held {
			remove(f)
		}
	}
	// The caller cannot release what it has not received yet.
	defer func() {
		if v := recover(); v != nil {
			release()
			panic(v)
		}
	}()

	fail := func(dr *draft, err error) (lost bool) {
		if !post.IsFinal(err) && w.patient(dr.dst, p) {
			dr.waiting = &outcome{kind: postponed, err: err}

			return false
		}
		dr.lost = true

		return true
	}
	fileLimit, left := w.src.Target.Limits()
	for _, m := range content.Media {
		active := false
		for _, dr := range drafts {
			active = active || dr.waiting == nil
		}
		if !active || ctx.Err() != nil {
			break
		}
		err := w.src.Target.Accept(m)
		var file post.Attached
		if err == nil {
			file, err = w.src.Origin.Fetch(ctx, m, min(fileLimit, left))
		}
		if err != nil {
			slog.Error("вложение не скачано", "channel", w.src.Title, "post", p.Key, "file", m.FileName(), "err", err)
			lost := false
			for _, dr := range drafts {
				if dr.waiting == nil && fail(dr, err) {
					lost = true
				}
			}
			if lost {
				problems = append(problems, fmt.Sprintf("%s: %v", m.FileName(), err))
			}

			continue
		}
		left -= file.Size
		func() {
			if w.src.Target.HoldsFiles() {
				held = append(held, file)
			} else {
				defer remove(file)
			}
			for _, dr := range drafts {
				if dr.waiting != nil {
					continue
				}
				upload, err := w.src.Target.Upload(ctx, file)
				if err != nil {
					slog.Error("вложение не загружено", "channel", w.src.Title, "post", p.Key, "file", m.FileName(), "to", dr.dst.Title, "err", err)
					if fail(dr, err) {
						problems = append(problems, fmt.Sprintf("%s → «%s»: %v", m.FileName(), dr.dst.Title, err))
					}

					continue
				}
				dr.uploads = append(dr.uploads, upload)
			}
		}()
	}

	return problems, release
}

func (w *worker) publish(ctx context.Context, p store.Pending, content post.Content, dr *draft) (outcome, error) {
	text := content.Text.Clone()
	linked := content.Lost || dr.lost
	if linked {
		text.Append(content.Link)
	}
	messages := w.src.Target.Compose(text, dr.uploads, content.Preview)
	if len(messages) == 0 {
		return outcome{kind: rejected, err: errNothingLeft}, nil
	}
	d := w.delivery(p, dr.dst)
	err := d.Plan(ctx, messages, linked)
	if err == nil {
		err = d.Send(ctx, messages, func(ctx context.Context, m post.Message) ([]string, error) {
			return w.src.Target.Send(ctx, dr.dst.Key, m)
		})
	}

	return w.judge(ctx, dr.dst, err)
}

func (w *worker) reportParsing(ctx context.Context, p store.Pending, ok bool, err error) error {
	slog.Warn("пост разобран не полностью", "channel", w.src.Key, "post", p.Key, "err", err)
	if w.warned == p.Key { // the post is being tried again
		return nil
	}
	w.warned = p.Key
	action := "переносим доступную часть"
	if !ok {
		action = "пост пропущен"
	}

	return w.tell(ctx, fmt.Sprintf("пост %s из %s разобран не полностью, %s: %v", p.Key, w.src.Key, action, err))
}
