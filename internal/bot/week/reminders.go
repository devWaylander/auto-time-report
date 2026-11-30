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
	"github.com/devWaylander/auto-time-report/internal/parser"
	"github.com/devWaylander/auto-time-report/internal/store"
)

// DailyReminder сообщает об отсутствии поста текущей недели или записей за сегодня
func (b *Service) DailyReminder(ctx context.Context, date time.Time) error {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	if !sameDay(date, b.today()) {
		return nil
	}
	if handled, err := b.checkUnclosedWeek(ctx, false); handled || err != nil {
		return err
	}
	week := calendar.WeekStart(date)
	post, err := b.store.WeekPostForWeek(ctx, b.userID, week)
	if errors.Is(err, store.ErrNotFound) {
		view := b.viewOf(ctx, weekState{}, errNoPost, false, "")
		return b.showActive(ctx, missingPostReminder, view, store.ActiveWeekView{WeekStart: week})
	}
	if err != nil {
		return err
	}
	// Пост мог прийти после проверки в планировщике
	if report, parseErr := parser.Parse(post.Text, b.cfg.DefaultIssue, date); parseErr == nil && report.DayTotal(date) > 0 {
		return nil
	}
	message, err := b.chat.Send(ctx, fmt.Sprintf("📝 В посте недели отсутствуют записи за сегодня (%s %s)",
		strings.ToLower(calendar.ShortWeekday(date.Weekday())), date.Format("02.01")), StatusKeyboard(postURL(post.ChatID, post.MessageID)))
	if err != nil {
		return err
	}
	if err := b.store.SaveDailyReminderMessage(context.WithoutCancel(ctx), b.userID, date, message.ID); err != nil {
		if b.retireMessage(ctx, message.ID, "Напоминание будет отправлено повторно") {
			return err
		}
		slog.Error("save daily reminder message", "error", err)
	}
	return nil
}

// DeadlineReminder напоминает записать часы незаконченной недели к расчётной дате
func (b *Service) DeadlineReminder(ctx context.Context, cutoff time.Time) error {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	today := b.today()
	if today.After(cutoff) {
		return nil
	}
	if handled, err := b.checkUnclosedWeek(ctx, false); handled || err != nil {
		return err
	}
	recorded, err := b.weekRecordedThrough(ctx, today)
	if err != nil || recorded {
		return err
	}
	post, err := b.currentWeekPost(ctx)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	text := fmt.Sprintf("⏰ До 18:00 нужно записать в Jira часы по %s включительно\n\n"+
		"Отправка на проверку - в пятницу\n\n"+
		"/submit → «✍️ Записать»", cutoff.Format("02.01"))
	markup := StatusKeyboard(postURL(post.ChatID, post.MessageID))
	markup.InlineKeyboard = append(markup.InlineKeyboard, []models.InlineKeyboardButton{chat.HideButton()})
	_, err = b.chat.Send(ctx, text, markup)
	return err
}

func (b *Service) weekRecordedThrough(ctx context.Context, today time.Time) (bool, error) {
	monday := calendar.WeekStart(today)
	subs, err := b.store.SubmissionsBetween(ctx, b.userID, monday, today)
	if err != nil {
		return false, err
	}
	hours := make(map[string]time.Duration)
	for _, sub := range subs {
		hours[sub.WorkDate.Format(time.DateOnly)] += sub.Duration
	}
	for d := monday; !d.After(today); d = d.AddDate(0, 0, 1) {
		kind, _ := b.cal.Day(ctx, d)
		if hours[d.Format(time.DateOnly)] >= kind.Norm() {
			continue
		}
		onVacation, err := b.store.OnVacation(ctx, b.userID, d)
		if err != nil || !onVacation {
			return false, err
		}
	}
	return true, nil
}

// ReconcileMessages повторяет уборку после сбоя или перезапуска бота
func (b *Service) ReconcileMessages(ctx context.Context) {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	b.finishWeekCards(ctx)
	posts, err := b.store.PendingArchiveButtons(ctx, b.userID, b.cfg.ChannelID)
	if err != nil {
		slog.Warn("load pending archive buttons", "error", err)
	}
	for _, post := range posts {
		b.syncBotButton(ctx, post, nil)
	}
	if err := b.resumeWaitingWeek(ctx); err != nil {
		slog.Warn("resume waiting week", "error", err)
	}

	now := b.now()
	week := calendar.WeekStart(now)
	for _, start := range []time.Time{week, week.AddDate(0, 0, -7)} {
		reminders, err := b.store.DailyReminderMessages(ctx, b.userID, start, start.AddDate(0, 0, 6))
		if err != nil {
			slog.Warn("load daily reminder messages", "error", err)
			return
		}
		if len(reminders) == 0 {
			continue
		}
		post, err := b.store.WeekPostForWeek(ctx, b.userID, start)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				slog.Warn("load week for daily reminders", "error", err)
			}
			continue
		}
		if report, err := parser.Parse(post.Text, b.cfg.DefaultIssue, now); err == nil {
			b.retireResolvedDailyReminders(ctx, report, reminders)
		}
	}
}

// removeResolvedDailyReminders убирает напоминания за заполненные даты, вызывать под postMu
func (b *Service) removeResolvedDailyReminders(ctx context.Context, report parser.Report, week time.Time) {
	reminders, err := b.store.DailyReminderMessages(ctx, b.userID, week, week.AddDate(0, 0, 6))
	if err != nil {
		slog.Warn("load daily reminder messages", "error", err)
		return
	}
	b.retireResolvedDailyReminders(ctx, report, reminders)
}

func (b *Service) retireResolvedDailyReminders(ctx context.Context, report parser.Report, reminders []store.DailyReminderMessage) {
	for _, reminder := range reminders {
		date := time.Date(reminder.Date.Year(), reminder.Date.Month(), reminder.Date.Day(), 0, 0, 0, 0, b.now().Location())
		if report.DayTotal(date) == 0 {
			continue
		}
		if !b.retireMessage(ctx, reminder.MessageID, "Записи за "+date.Format("02.01")+" добавлены") {
			continue
		}
		if err := b.store.ClearDailyReminderMessage(context.WithoutCancel(ctx), b.userID, reminder); err != nil {
			slog.Warn("forget daily reminder message", "error", err)
		}
	}
}

// WeeklyPreview - напоминание notify: превью недели с кнопками
func (b *Service) WeeklyPreview(ctx context.Context) error {
	return b.showPreview(ctx, true, "📅 Конец рабочей недели, подготовлен предпросмотр перед отправкой")
}
