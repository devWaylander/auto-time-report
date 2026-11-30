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
	replaceMissingPostCard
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
	if !sameWeek && next.PostID == 0 {
		return replaceMissingPostCard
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
	case replaceMissingPostCard:
		// Если старое превью уже нельзя удалить, используем его для новой недели
		if err := b.deleteMessage(ctx, b.cfg.OwnerID, old.MessageID); err == nil || strings.Contains(err.Error(), "message to delete not found") {
			b.clearActive(ctx)
			old = store.ActiveWeekView{}
		} else if err := b.editMessage(ctx, old.MessageID, v.text, v.markup); err == nil {
			next.MessageID = old.MessageID
			b.saveActive(ctx, next)
			return nil
		}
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
	b.saveActive(ctx, next)
	if action == archiveAndReplace {
		b.archiveActive(ctx, old, archive)
	} else if old.MessageID != 0 && old.MessageID != next.MessageID {
		b.retireActive(ctx, old, next)
	}
	return nil
}

func (b *Bot) saveActive(ctx context.Context, next store.ActiveWeekView) {
	b.active = next
	if err := b.store.SaveActiveWeekView(context.WithoutCancel(ctx), b.userID, next); err != nil {
		slog.Error("save active preview", "error", err)
	}
}

func (b *Bot) retireActive(ctx context.Context, old, next store.ActiveWeekView) {
	text := "Предпросмотр устарел"
	if !sameDay(old.WeekStart, next.WeekStart) {
		text = fmt.Sprintf("Неделя с %s · прошлый предпросмотр", old.WeekStart.Format("02.01.2006"))
	}
	b.retireMessage(ctx, old.MessageID, text)
}
