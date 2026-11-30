package week

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/calendar"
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
func (b *Service) showActive(ctx context.Context, event cardEvent, v weekView, next store.ActiveWeekView) error {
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
		msg, err := b.chat.Send(ctx, v.text, v.markup)
		if err != nil {
			return err
		}
		next.MessageID = msg.ID
	} else if err := b.chat.Edit(ctx, next.MessageID, v.text, v.markup); err != nil {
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
func (b *Service) finishWeekCards(ctx context.Context) {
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

func (b *Service) finishWeekCard(ctx context.Context, card store.WeekCardCleanup) error {
	if card.ArchivePostID != 0 {
		archive, err := b.store.WeekArchive(ctx, b.userID, b.cfg.ChannelID, card.ArchivePostID)
		if err == nil {
			text, markup := b.weekArchiveView(card.ArchivePostID, archive)
			err = b.chat.Edit(ctx, card.MessageID, text, markup)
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

// showPreview показывает текущую неделю, новый предпросмотр заменяет прежний
func (b *Service) showPreview(ctx context.Context, submit bool, header string) error {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	return b.showPreviewLocked(ctx, submit, cardRequested, header)
}

func (b *Service) showPreviewLocked(ctx context.Context, submit bool, event cardEvent, header string) error {
	if handled, err := b.checkUnclosedWeek(ctx, true); handled || err != nil {
		return err
	}
	week := calendar.WeekStart(b.now())
	w, err := b.loadWeek(ctx)
	if err == nil {
		b.removeResolvedDailyReminders(ctx, w.report, week)
	}
	v := b.viewOf(ctx, w, err, submit, header)
	b.syncWeekArchive(ctx, w.post, v, nil)
	if v.live || errors.Is(err, errNoPost) {
		return b.showActive(ctx, event, v, store.ActiveWeekView{
			PostID: w.post.ID, WeekStart: week,
			Problems: v.problems, Submit: submit, Header: header,
		})
	}
	_, err = b.chat.Send(ctx, v.text, v.markup)
	return err
}

// retireMessage удаляет старое сообщение или сворачивает его до одной строки без кнопок
func (b *Service) retireMessage(ctx context.Context, messageID int, text string) bool {
	if err := b.removeOrCollapse(ctx, messageID, text); err != nil {
		slog.Warn("retire message", "error", err)
		return false
	}
	return true
}

func (b *Service) removeOrCollapse(ctx context.Context, messageID int, text string) error {
	err := b.chat.Delete(ctx, b.chat.OwnerID, messageID)
	if err == nil || strings.Contains(err.Error(), "message to delete not found") {
		return nil
	}
	if !strings.Contains(err.Error(), "message can't be deleted") {
		return err
	}
	noButtons := models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}
	err = b.chat.Edit(ctx, messageID, text, noButtons)
	if err != nil && strings.Contains(err.Error(), "message to edit not found") {
		return nil
	}
	return err
}

func (b *Service) clearActive(ctx context.Context) {
	if err := b.store.DeleteActiveWeekView(context.WithoutCancel(ctx), b.userID); err != nil {
		slog.Error("forget active preview", "error", err)
		return
	}
	b.active = store.ActiveWeekView{}
}

func (b *Service) hideMessage(ctx context.Context, messageID int) bool {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	if messageID == 0 || !b.retireMessage(ctx, messageID, "Сообщение скрыто") {
		return false
	}
	if err := b.store.ForgetHiddenWeekCard(context.WithoutCancel(ctx), b.userID, messageID); err != nil {
		slog.Warn("forget hidden week card", "error", err)
		return false
	}
	if b.active.MessageID == messageID {
		b.active = store.ActiveWeekView{}
	}
	return true
}

func (b *Service) onHide(ctx context.Context, cq *models.CallbackQuery, messageID int) {
	answer := ""
	if cq.Data != chat.HideCallback {
		commandID := chat.HiddenCommandID(cq.Message.Message)
		if commandID == 0 || chat.HideCommandButton(commandID).CallbackData != cq.Data {
			b.chat.Answer(ctx, cq, "Кнопка устарела", false)
			return
		}
		err := b.chat.Delete(ctx, b.chat.OwnerID, commandID)
		if err != nil && !strings.Contains(err.Error(), "message to delete not found") {
			if !strings.Contains(err.Error(), "message can't be deleted") {
				slog.Warn("delete hidden command", "error", err)
				b.chat.Answer(ctx, cq, "Не удалось удалить команду, можно повторить", false)
				return
			}
			answer = "Telegram уже не разрешает удалить команду"
		}
	}
	if !b.hideMessage(ctx, messageID) {
		answer = "Не удалось скрыть сообщение"
	}
	b.chat.Answer(ctx, cq, answer, false)
}

func (b *Service) onPreviewButton(ctx context.Context, cq *models.CallbackQuery, messageID int) {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	if messageID == 0 || messageID != b.active.MessageID {
		b.chat.Answer(ctx, cq, "Предпросмотр устарел", false)
		return
	}
	header, submit := b.active.Header, cq.Data == viewSubmit
	if b.active.WeekStart.Format(time.DateOnly) != calendar.WeekStart(b.now()).Format(time.DateOnly) {
		header, submit = "", false
	}
	b.chat.Answer(ctx, cq, "Обновлено", false)
	if err := b.showPreviewLocked(ctx, submit, cardRefreshed, header); err != nil {
		slog.Error("refresh preview", "error", err)
	}
}

// HandleCallback распознаёт кнопки недельной карточки
func (b *Service) HandleCallback(ctx context.Context, cq *models.CallbackQuery, messageID int, dialog SubmissionDialog) bool {
	switch {
	case strings.HasPrefix(cq.Data, submitPrefix):
		b.onSubmitButton(ctx, cq, messageID, dialog)
	case cq.Data == viewStatus || cq.Data == viewSubmit || strings.HasPrefix(cq.Data, noticePrefix):
		b.onPreviewButton(ctx, cq, messageID)
	case cq.Data == viewNew:
		b.chat.Answer(ctx, cq, "", false)
		b.SendPreview(ctx, false)
	case cq.Data == chat.HideCallback || strings.HasPrefix(cq.Data, chat.HideCallback+":"):
		b.onHide(ctx, cq, messageID)
	default:
		return false
	}
	return true
}
