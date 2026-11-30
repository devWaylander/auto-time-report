// Package notify планирует напоминания о рабочем дне, неделе и расчётном периоде по локальным данным
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/parser"
	"github.com/devWaylander/auto-time-report/internal/store"
)

// Output отправляет напоминания пользователю, реализуется ботом
type Output interface {
	ReconcileMessages(ctx context.Context)
	RemindUnclosedWeek(ctx context.Context) (bool, error)
	// DailyReminder - за сегодня в посте нет записей
	DailyReminder(ctx context.Context, date time.Time) error
	DeadlineReminder(ctx context.Context, cutoff time.Time) error
	// WeeklyPreview - превью недели с кнопками отправки
	WeeklyPreview(ctx context.Context) error
}

type Calendar interface {
	Day(ctx context.Context, date time.Time) (calendar.DayKind, error)
}

type Notifier struct {
	store        *store.Store
	cal          Calendar
	out          Output
	loc          *time.Location
	userID       int64
	defaultIssue string
}

func New(st *store.Store, cal Calendar, out Output, loc *time.Location, userID int64, defaultIssue string) *Notifier {
	return &Notifier{store: st, cal: cal, out: out, loc: loc, userID: userID, defaultIssue: defaultIssue}
}

// Run проверяет раз в минуту, пока не отменят контекст
func (n *Notifier) Run(ctx context.Context, weekClosed <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := n.Tick(ctx, time.Now()); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("reminders", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-weekClosed:
		}
	}
}

// Tick - одна проверка на момент now; каждое напоминание уходит не больше раза в день, даже после рестарта
func (n *Notifier) Tick(ctx context.Context, now time.Time) error {
	now = now.In(n.loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, n.loc)
	n.out.ReconcileMessages(ctx)

	st, err := n.store.Settings(ctx, n.userID)
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	if now.Before(st.PausedUntil) {
		return nil
	}
	onVacation, err := n.store.OnVacation(ctx, n.userID, today)
	if err != nil {
		return err
	}
	if onVacation {
		return nil
	}

	kind, err := n.cal.Day(ctx, today)
	if err != nil {
		// Календарь вернул пятидневку по умолчанию, напоминать всё равно можно
		slog.Warn("production calendar unavailable, using Mon-Fri", "error", err)
	}
	if kind == calendar.Off {
		return nil
	}

	daily := st.DailyEnabled && reached(now, today, st.DailyTime)
	weekly := st.WeeklyEnabled && reached(now, today, st.WeeklyTime)
	var errs []error
	if weekly {
		day, err := n.weeklyDay(ctx, today, st.WeeklyWeekday)
		errs = append(errs, err)
		weekly = err == nil && day.Equal(today)
	}
	var cutoff time.Time
	if st.DeadlineEnabled && reached(now, today, st.DeadlineTime) {
		cutoff = n.deadlineToday(ctx, today)
	}
	if daily || weekly || !cutoff.IsZero() {
		if blocked, err := n.out.RemindUnclosedWeek(ctx); blocked || err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	if !cutoff.IsZero() {
		errs = append(errs, n.send(ctx, store.NotificationDeadline, cutoff, func() error {
			return n.out.DeadlineReminder(ctx, cutoff)
		}))
	}
	if daily {
		errs = append(errs, n.daily(ctx, now, today))
	}
	if weekly {
		errs = append(errs, n.weekly(ctx, today))
	}
	return errors.Join(errs...)
}

// weeklyDay - в какой день этой недели слать превью: выбранный день, а если он выходной или праздник,
// ближайший рабочий день перед ним на той же неделе
func (n *Notifier) weeklyDay(ctx context.Context, today time.Time, weekday time.Weekday) (time.Time, error) {
	monday := calendar.WeekStart(today)
	day := monday.AddDate(0, 0, (int(weekday)+6)%7)
	for ; !day.Before(monday); day = day.AddDate(0, 0, -1) {
		kind, _ := n.cal.Day(ctx, day)
		if kind != calendar.Off {
			return day, nil
		}
	}
	return time.Time{}, nil
}

func (n *Notifier) daily(ctx context.Context, now, today time.Time) error {
	has, err := n.postHasDate(ctx, now, today)
	if err != nil || has {
		return err
	}
	return n.send(ctx, store.NotificationDaily, today, func() error { return n.out.DailyReminder(ctx, today) })
}

func (n *Notifier) weekly(ctx context.Context, today time.Time) error {
	return n.send(ctx, store.NotificationWeekly, today, func() error { return n.out.WeeklyPreview(ctx) })
}

// send отправляет напоминание не больше раза за день; если отправить не вышло, следующая проверка попробует снова
func (n *Notifier) send(ctx context.Context, kind store.NotificationKind, day time.Time, deliver func() error) error {
	claimed, err := n.store.ClaimNotification(ctx, n.userID, kind, day)
	if err != nil || !claimed {
		return err
	}
	if err := deliver(); err != nil {
		return errors.Join(fmt.Errorf("send %s reminder: %w", kind, err),
			n.store.ReleaseNotification(context.WithoutCancel(ctx), n.userID, kind, day))
	}
	return nil
}

// postHasDate - есть ли в посте этой недели записи за дату. Пост с ошибками считается без записей:
// об ошибках бот уже написал при правке, а напоминание лишним не будет
func (n *Notifier) postHasDate(ctx context.Context, now, date time.Time) (bool, error) {
	post, err := n.store.WeekPostForWeek(ctx, n.userID, calendar.WeekStart(date))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	report, err := parser.Parse(post.Text, n.defaultIssue, now)
	if err != nil {
		return false, nil
	}
	return report.DayTotal(date) > 0, nil
}

// reached - наступило ли время ЧЧ:ММ в этот день
func reached(now, today time.Time, hhmm string) bool {
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		return false
	}
	at := today.Add(time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute)
	return !now.Before(at)
}
