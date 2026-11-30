package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/devWaylander/auto-time-report/internal/store"
)

type cardEvent int

const (
	cardRequested cardEvent = iota
	cardRefreshed
	postChanged
	postInvalid
	missingPostReminder
)

type cardAction int

const (
	keepCard cardAction = iota
	editCard
	sendCard
	archiveAndReplace
)

// chooseCardAction решает, что увидит владелец после события текущей недели
func chooseCardAction(event cardEvent, old, next store.ActiveWeekView, closed bool) cardAction {
	edited := event == postChanged || event == postInvalid
	if old.MessageID == 0 {
		if edited && next.Problems == "" {
			return keepCard
		}
		return sendCard
	}

	sameWeek := sameDay(old.WeekStart, next.WeekStart)
	if !sameWeek && closed {
		return archiveAndReplace
	}
	if event == cardRefreshed {
		return editCard
	}
	if event == missingPostReminder && sameWeek && old.Header != "" {
		return keepCard
	}
	if edited {
		waitingForPost := old.PostID == 0 && event == postChanged
		sameProblem := old.PostID == next.PostID && old.Problems == next.Problems
		if next.Problems == "" || sameWeek && (waitingForPost || sameProblem) {
			return editCard
		}
	}
	return sendCard
}

// showActive обновляет активную карточку и сохраняет итог закрытой недели при переходе
func (b *Bot) showActive(ctx context.Context, event cardEvent, v weekView, next store.ActiveWeekView) error {
	old := b.active
	rollover := old.MessageID != 0 && !sameDay(old.WeekStart, next.WeekStart)
	var archive store.WeekArchive
	if rollover && old.PostID != 0 {
		var err error
		archive, err = b.store.WeekArchive(ctx, b.userID, b.cfg.ChannelID, old.PostID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	action := chooseCardAction(event, old, next, archive.Text != "")
	switch action {
	case keepCard:
		return nil
	case editCard:
		next.MessageID = old.MessageID
	}
	if next.MessageID == 0 {
		msg, err := b.send(ctx, v.text, v.markup)
		if err != nil {
			return err
		}
		next.MessageID = msg.ID
	} else if err := b.editMessage(ctx, next.MessageID, v.text, v.markup); err != nil {
		if strings.Contains(err.Error(), "message to edit not found") {
			b.clearActive(ctx)
		}
		return err
	}
	previous := store.WeekCardCleanup{}
	if old.MessageID != 0 && old.MessageID != next.MessageID {
		previous.MessageID = old.MessageID
		previous.FallbackText = "Предпросмотр устарел"
		if rollover {
			previous.FallbackText = fmt.Sprintf("Неделя с %s · прошлый предпросмотр", old.WeekStart.Format("02.01.2006"))
		}
		if action == archiveAndReplace {
			previous.ArchivePostID = old.PostID
		}
	}
	dbCtx := context.WithoutCancel(ctx)
	if err := b.store.SaveActiveWeekView(dbCtx, b.userID, next, previous); err != nil {
		if next.MessageID != old.MessageID {
			b.retireMessage(dbCtx, next.MessageID, "Предпросмотр не сохранён")
		}
		return err
	}
	b.active = next
	if previous.MessageID != 0 {
		b.finishWeekCards(ctx)
	}
	return nil
}

// finishWeekCards завершает сохранённые переходы. Вызывается под postMu после отправки и из планировщика
func (b *Bot) finishWeekCards(ctx context.Context) {
	cards, err := b.store.PendingWeekCards(ctx, b.userID)
	if err != nil {
		slog.Error("load pending week cards", "error", err)
		return
	}
	for _, card := range cards {
		if err := b.finishWeekCard(ctx, card); err != nil {
			slog.Warn("finish week card", "message_id", card.MessageID, "error", err)
		}
	}
}

func (b *Bot) finishWeekCard(ctx context.Context, card store.WeekCardCleanup) error {
	if card.ArchivePostID != 0 {
		archive, err := b.store.WeekArchive(ctx, b.userID, b.cfg.ChannelID, card.ArchivePostID)
		if err == nil {
			text, markup := b.weekArchiveView(card.ArchivePostID, archive)
			err = b.editMessage(ctx, card.MessageID, text, markup)
			if err != nil {
				if strings.Contains(err.Error(), "message to edit not found") || strings.Contains(err.Error(), "message can't be edited") {
					slog.Warn("archive card unavailable", "message_id", card.MessageID, "error", err)
					return b.store.ForgetHiddenWeekCard(context.WithoutCancel(ctx), b.userID, card.MessageID)
				}
				return err
			}
			return b.store.ClearWeekCardCleanup(context.WithoutCancel(ctx), b.userID, card.MessageID)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if err := b.removeOrCollapse(ctx, card.MessageID, card.FallbackText); err != nil {
		if !strings.Contains(err.Error(), "message can't be edited") {
			return err
		}
		slog.Warn("old card cannot be collapsed", "message_id", card.MessageID, "error", err)
	}
	return b.store.ClearWeekCardCleanup(context.WithoutCancel(ctx), b.userID, card.MessageID)
}
