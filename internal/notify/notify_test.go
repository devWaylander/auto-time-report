package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/store"
	"github.com/devWaylander/auto-time-report/internal/store/storetest"
)

var tz = time.FixedZone("UTC+7", 7*60*60)

type fakeOutput struct {
	daily     []time.Time
	deadlines []time.Time
	weekly    int
	// Сколько следующих отправок упадёт
	failures int
}

func (f *fakeOutput) ReconcileMessages(context.Context) {}

func (*fakeOutput) RemindUnclosedWeek(context.Context) (bool, error) { return false, nil }

func (f *fakeOutput) DailyReminder(_ context.Context, date time.Time) error {
	if f.failures > 0 {
		f.failures--
		return errors.New("telegram is down")
	}
	f.daily = append(f.daily, date)
	return nil
}

func (f *fakeOutput) WeeklyPreview(context.Context) error {
	f.weekly++
	return nil
}

func (f *fakeOutput) DeadlineReminder(_ context.Context, cutoff time.Time) error {
	f.deadlines = append(f.deadlines, cutoff)
	return nil
}

type fakeCalendar map[string]calendar.DayKind

func (f fakeCalendar) Day(_ context.Context, date time.Time) (calendar.DayKind, error) {
	if k, ok := f[date.Format("2006-01-02")]; ok {
		return k, nil
	}
	if wd := date.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return calendar.Off, nil
	}
	return calendar.Working, nil
}

func setup(t *testing.T, cal fakeCalendar) (*Notifier, *fakeOutput, *store.Store, store.User) {
	t.Helper()
	st, err := store.Open(context.Background(), storetest.NewDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u, err := st.EnsureUser(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	out := &fakeOutput{}
	return New(st, cal, out, tz, u.ID, "ABC-1"), out, st, u
}

func at(d, h, m int) time.Time {
	return time.Date(2026, 10, d, h, m, 0, 0, tz)
}

func savePost(t *testing.T, st *store.Store, u store.User, text string) {
	t.Helper()
	_, _, err := st.SaveWeekPost(context.Background(), store.WeekPost{
		UserID: u.ID, ChatID: -100, MessageID: 1, Text: text, PostedAt: at(19, 9, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDailyReminder(t *testing.T) {
	n, out, st, u := setup(t, nil)
	ctx := context.Background()
	savePost(t, st, u, "19.10\nРабота - 8ч")

	// Вторник 20.10: до 19:00 молчим
	if err := n.Tick(ctx, at(20, 18, 59)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 0 {
		t.Fatal("reminded before daily time")
	}

	// После 19:00 напоминаем один раз, даже если проверок много
	for _, m := range []int{0, 1, 30} {
		if err := n.Tick(ctx, at(20, 19, m)); err != nil {
			t.Fatal(err)
		}
	}
	if len(out.daily) != 1 || !out.daily[0].Equal(time.Date(2026, 10, 20, 0, 0, 0, 0, tz)) {
		t.Fatalf("daily reminders = %v, want one for 20.10", out.daily)
	}

	// День уже записан - напоминания нет
	n2, out2, st2, u2 := setup(t, nil)
	savePost(t, st2, u2, "20.10\nРабота - 8ч")
	if err := n2.Tick(ctx, at(20, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if len(out2.daily) != 0 {
		t.Fatal("reminded although today is in the post")
	}
}

func TestNoRemindersOnDaysOff(t *testing.T) {
	n, out, _, _ := setup(t, fakeCalendar{"2026-11-04": calendar.Off})
	ctx := context.Background()
	// Суббота и праздник в среду
	for _, now := range []time.Time{at(24, 20, 0), time.Date(2026, 11, 4, 20, 0, 0, 0, tz)} {
		if err := n.Tick(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if len(out.daily) != 0 || out.weekly != 0 {
		t.Fatalf("reminders on days off: %+v", out)
	}
}

func TestWeeklyPreview(t *testing.T) {
	n, out, st, u := setup(t, nil)
	ctx := context.Background()
	savePost(t, st, u, "23.10\nРабота - 8ч")

	// Пятница 23.10, по умолчанию превью в 16:00
	if err := n.Tick(ctx, at(23, 15, 59)); err != nil {
		t.Fatal(err)
	}
	if out.weekly != 0 {
		t.Fatal("weekly preview before time")
	}
	for range 3 {
		if err := n.Tick(ctx, at(23, 16, 5)); err != nil {
			t.Fatal(err)
		}
	}
	if out.weekly != 1 {
		t.Fatalf("weekly previews = %d, want 1", out.weekly)
	}

	// Не пятница - не шлём
	n2, out2, _, _ := setup(t, nil)
	if err := n2.Tick(ctx, at(22, 17, 0)); err != nil {
		t.Fatal(err)
	}
	if out2.weekly != 0 {
		t.Fatal("weekly preview on the wrong weekday")
	}
}

func TestPauseAndVacation(t *testing.T) {
	n, out, st, u := setup(t, nil)
	ctx := context.Background()

	s, err := st.Settings(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.PausedUntil = at(21, 0, 0)
	if err := st.UpdateSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := n.Tick(ctx, at(20, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 0 {
		t.Fatal("reminded during pause")
	}

	if _, err := st.AddVacation(ctx, u.ID, at(21, 0, 0), at(22, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := n.Tick(ctx, at(21, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 0 {
		t.Fatal("reminded on vacation")
	}

	if err := n.Tick(ctx, at(23, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 1 {
		t.Fatalf("daily reminders after vacation = %d, want 1", len(out.daily))
	}
}

func TestDisabled(t *testing.T) {
	n, out, st, u := setup(t, nil)
	ctx := context.Background()
	s, err := st.Settings(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	s.DailyEnabled, s.WeeklyEnabled = false, false
	if err := st.UpdateSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := n.Tick(ctx, at(23, 20, 0)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 0 || out.weekly != 0 {
		t.Fatalf("reminders while disabled: %+v", out)
	}
}

func TestFailedReminderIsRetried(t *testing.T) {
	n, out, _, _ := setup(t, nil)
	ctx := context.Background()
	out.failures = 1

	if err := n.Tick(ctx, at(20, 19, 0)); err == nil {
		t.Fatal("expected error from failed delivery")
	}
	if err := n.Tick(ctx, at(20, 19, 1)); err != nil {
		t.Fatal(err)
	}
	if len(out.daily) != 1 {
		t.Fatalf("daily reminders = %d, want 1 after retry", len(out.daily))
	}
}

func TestWeeklyPreviewMovesOffHoliday(t *testing.T) {
	// Пятница 23.10 - праздник: превью приходит в четверг
	n, out, _, _ := setup(t, fakeCalendar{"2026-10-23": calendar.Off})
	ctx := context.Background()
	if err := n.Tick(ctx, at(22, 16, 30)); err != nil {
		t.Fatal(err)
	}
	if out.weekly != 1 {
		t.Fatalf("weekly previews on Thursday = %d, want 1", out.weekly)
	}

	// Обычная неделя: в четверг превью нет
	n2, out2, _, _ := setup(t, nil)
	if err := n2.Tick(ctx, at(22, 16, 30)); err != nil {
		t.Fatal(err)
	}
	if out2.weekly != 0 {
		t.Fatal("weekly preview on Thursday of a normal week")
	}
}

func TestDeadlineSchedule(t *testing.T) {
	for _, tc := range []struct {
		today, cutoff string
		holidays      fakeCalendar
	}{
		{"2026-10-15", "2026-10-15", nil},
		{"2026-06-30", "2026-06-30", nil},
		{"2026-03-30", "", nil},
		{"2026-03-31", "2026-03-31", nil},
		{"2023-02-28", "2023-02-28", nil},
		{"2024-02-29", "2024-02-29", nil},
		{"2026-07-14", "2026-07-15", fakeCalendar{"2026-07-15": calendar.Off}},
		{"2026-07-15", "", fakeCalendar{"2026-07-15": calendar.Off}},
		{"2026-05-15", "", nil}, // пятница
		{"2026-11-13", "", nil}, // 15-е в воскресенье, в пятницу обычное закрытие
	} {
		t.Run(tc.today, func(t *testing.T) {
			n, out, _, _ := setup(t, tc.holidays)
			day, err := time.ParseInLocation(time.DateOnly, tc.today, tz)
			if err != nil {
				t.Fatal(err)
			}
			tick := func(at time.Time) {
				t.Helper()
				if err := n.Tick(t.Context(), at.UTC()); err != nil {
					t.Fatal(err)
				}
			}
			tick(day.Add(14*time.Hour - time.Minute))
			if len(out.deadlines) != 0 {
				t.Fatal("deadline reminder before 14:00")
			}
			tick(day.Add(14 * time.Hour))
			tick(day.Add(15 * time.Hour))
			if tc.cutoff == "" {
				if len(out.deadlines) != 0 {
					t.Fatalf("unexpected reminder: %v", out.deadlines)
				}
			} else if len(out.deadlines) != 1 || out.deadlines[0].Format(time.DateOnly) != tc.cutoff {
				t.Fatalf("deadlines = %v, want one for %s", out.deadlines, tc.cutoff)
			}
		})
	}
}

func TestDeadlineRespectsSettings(t *testing.T) {
	n, out, st, u := setup(t, nil)
	ctx := t.Context()
	settings, err := st.Settings(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	try := func(hour int, want int) {
		t.Helper()
		if err := st.UpdateSettings(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if err := n.Tick(ctx, at(15, hour, 0)); err != nil || len(out.deadlines) != want {
			t.Fatalf("deadline reminders at %d: %v, err=%v", hour, out.deadlines, err)
		}
	}
	settings.DeadlineEnabled = false
	try(14, 0)
	settings.DeadlineEnabled, settings.DeadlineTime = true, "15:00"
	try(14, 0)
	settings.PausedUntil = at(16, 0, 0)
	try(15, 0)
	settings.PausedUntil = time.Time{}
	if _, err := st.AddVacation(ctx, u.ID, at(15, 0, 0), at(15, 0, 0)); err != nil {
		t.Fatal(err)
	}
	try(15, 0)
	if err := st.CancelVacations(ctx, u.ID, at(15, 0, 0)); err != nil {
		t.Fatal(err)
	}
	try(15, 1)
}
