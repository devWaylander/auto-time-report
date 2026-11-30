package week

import (
	"context"
	"errors"
	"fmt"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/store"
)

func (b *Service) unclosedWeek(ctx context.Context) (store.WeekPost, error) {
	return b.store.UnclosedWeek(ctx, b.userID, b.cfg.ChannelID, calendar.WeekStart(b.now()))
}

// RemindUnclosedWeek вызывается в срок обычного напоминания, до отметки о его доставке
func (b *Service) RemindUnclosedWeek(ctx context.Context) (bool, error) {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	return b.checkUnclosedWeek(ctx, false)
}

func (b *Service) checkUnclosedWeek(ctx context.Context, refresh bool) (bool, error) {
	for {
		post, err := b.unclosedWeek(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if blocked, err := b.showUnclosedWeek(ctx, post, refresh); blocked || err != nil {
			return blocked, err
		}
	}
}

// showUnclosedWeek держит карточку прошлой недели доступной до подтверждения её отправки
func (b *Service) showUnclosedWeek(ctx context.Context, post store.WeekPost, refresh bool) (bool, error) {
	week := b.postWeek(post)
	w, loadErr := b.loadWeekOf(ctx, post)
	if loadErr != nil && w.post.ID == 0 {
		return true, loadErr
	}
	const header = "Предыдущая неделя ещё не закрыта в Jira"
	view := b.viewOf(ctx, w, loadErr, true, header)
	if loadErr == nil {
		b.removeResolvedDailyReminders(ctx, w.report, week)
	}
	if view.archiveText != "" {
		return false, b.archiveUnclosedWeek(ctx, post, view.archiveText)
	}
	// После «Скрыть» напоминание остаётся в личке. Вернуть карточку можно кнопкой «Статус»
	hasOtherCard := b.active.MessageID != 0 && (b.active.PostID != post.ID || b.active.Header != header)
	if refresh || post.UnclosedNoticeID == 0 || hasOtherCard {
		next := store.ActiveWeekView{WeekStart: week, PostID: post.ID, Submit: true, Header: header, Problems: view.problems}
		event := cardRequested
		if b.active.PostID == post.ID {
			event = cardRefreshed
		}
		if post.Workflow == "waiting" {
			b.syncBotButton(ctx, post, nil)
		}
		if err := b.showActive(ctx, event, view, next); err != nil {
			return true, err
		}
	}
	if post.UnclosedNoticeID == 0 {
		text := fmt.Sprintf("📝 Неделя с %s ещё не закрыта в Jira\nЗавершить отправку можно из карточки недели", week.Format("02.01"))
		msg, err := b.chat.Send(ctx, text, StatusKeyboard(postURL(post.ChatID, post.MessageID)))
		if err != nil {
			return true, err
		}
		dbCtx := context.WithoutCancel(ctx)
		if err := b.store.SaveUnclosedNotice(dbCtx, post.ID, msg.ID); err != nil {
			b.retireMessage(dbCtx, msg.ID, "Неделя ожидает отправки")
			return true, err
		}
	}
	return true, nil
}

// archiveUnclosedWeek сохраняет итог на месте старой карточки и возобновляет обычное расписание
func (b *Service) archiveUnclosedWeek(ctx context.Context, post store.WeekPost, text string) error {
	cardID := 0
	if b.active.PostID == post.ID {
		cardID = b.active.MessageID
	}
	if err := b.store.CloseUnclosedWeek(context.WithoutCancel(ctx), post, text, cardID); err != nil {
		return err
	}
	if cardID != 0 {
		b.active = store.ActiveWeekView{}
	}
	post.ArchiveText = text
	b.syncBotButton(ctx, post, nil)
	b.finishWeekCards(ctx)
	select {
	case b.cfg.WeekClosed <- struct{}{}:
	default:
	}
	return nil
}

func (b *Service) resumeWaitingWeek(ctx context.Context) error {
	post, err := b.workingWeekPost(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || post.Workflow != "waiting" {
		return err
	}
	if !b.isCurrentWeek(post) {
		_, err := b.showUnclosedWeek(ctx, post, true)
		return err
	}
	return b.showPreviewLocked(ctx, false, cardRequested, "")
}
