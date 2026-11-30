package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devWaylander/auto-time-report/internal/store/storetest"
)

// newTestStore создаёт базу во временной папке с накатанными миграциями
func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), storetest.NewDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func date(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(dateLayout, s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestOpenRequiresMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	if _, err := Open(context.Background(), "sqlite:"+path); err == nil {
		t.Fatal("expected error for database without migrations")
	}
}

func TestOpenRequiresDailyReminderMigration(t *testing.T) {
	ctx := context.Background()
	url := storetest.NewDatabaseURL(t)
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(ctx, `ALTER TABLE notifications DROP COLUMN message_id;
		DELETE FROM schema_migrations WHERE version = '20261119150000'`)
	if err := errors.Join(err, s.Close()); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, url)
	if err == nil {
		_ = s.Close()
		t.Fatal("opened database without daily reminder migration")
	}
	if !strings.Contains(err.Error(), "make migrate-up") {
		t.Fatalf("missing migration hint in %v", err)
	}
}

func TestPathFromURL(t *testing.T) {
	tests := []struct {
		url     string
		want    string
		wantErr bool
	}{
		{url: "sqlite:./data/bot.db", want: "./data/bot.db"},
		{url: "sqlite:data/bot.db", want: "data/bot.db"},
		{url: "sqlite:/data/bot.db", want: "/data/bot.db"},
		{url: "sqlite:///data/bot.db", want: "/data/bot.db"},
		{url: "sqlite3:/data/bot.db", want: "/data/bot.db"},
		{url: "postgres://localhost/db", wantErr: true},
		{url: "sqlite:", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			got, err := pathFromURL(tt.url)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEnsureUserCreatesDefaultSettings(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != u.ID {
		t.Fatalf("EnsureUser created a duplicate: %d != %d", again.ID, u.ID)
	}

	st, err := s.Settings(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{
		UserID: u.ID, DailyEnabled: true, DailyTime: "19:00",
		WeeklyEnabled: true, WeeklyWeekday: time.Friday, WeeklyTime: "16:00",
		DeadlineEnabled: true, DeadlineTime: "14:00",
	}
	st.UpdatedAt = time.Time{}
	if st != want {
		t.Fatalf("default settings = %+v, want %+v", st, want)
	}

	if _, err := s.UserByTelegramID(ctx, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UserByTelegramID(unknown) error = %v, want ErrNotFound", err)
	}
}

func TestUpdateSettings(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	paused := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	st := Settings{
		UserID: u.ID, DailyEnabled: false, DailyTime: "20:30",
		WeeklyEnabled: true, WeeklyWeekday: time.Thursday, WeeklyTime: "15:00",
		DeadlineTime: "13:30",
		PausedUntil:  paused,
	}
	if err := s.UpdateSettings(ctx, st); err != nil {
		t.Fatal(err)
	}

	got, err := s.Settings(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	got.UpdatedAt = time.Time{}
	if !got.PausedUntil.Equal(paused) {
		t.Fatalf("PausedUntil = %v, want %v", got.PausedUntil, paused)
	}
	got.PausedUntil, st.PausedUntil = time.Time{}, time.Time{}
	if got != st {
		t.Fatalf("settings = %+v, want %+v", got, st)
	}

	st.DailyTime = "25:00"
	if err := s.UpdateSettings(ctx, st); err == nil {
		t.Fatal("expected CHECK constraint error for invalid time")
	}
}

func TestVacations(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.AddVacation(ctx, u.ID, date(t, "2026-10-27"), date(t, "2026-10-31")); err != nil {
		t.Fatal(err)
	}

	for d, want := range map[string]bool{
		"2026-10-26": false,
		"2026-10-27": true,
		"2026-10-29": true,
		"2026-10-31": true,
		"2026-11-01": false,
	} {
		got, err := s.OnVacation(ctx, u.ID, date(t, d))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("OnVacation(%s) = %v, want %v", d, got, want)
		}
	}

	upcoming, err := s.UpcomingVacations(ctx, u.ID, date(t, "2026-10-31"))
	if err != nil {
		t.Fatal(err)
	}
	if len(upcoming) != 1 || !upcoming[0].Start.Equal(date(t, "2026-10-27")) {
		t.Fatalf("upcoming vacations = %+v", upcoming)
	}
	if upcoming, _ := s.UpcomingVacations(ctx, u.ID, date(t, "2026-11-01")); len(upcoming) != 0 {
		t.Fatalf("finished vacation is still upcoming: %+v", upcoming)
	}

	if err := s.CancelVacations(ctx, u.ID, date(t, "2026-10-28")); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.OnVacation(ctx, u.ID, date(t, "2026-10-29")); got {
		t.Fatal("vacation is still active after cancel")
	}

	if _, err := s.AddVacation(ctx, u.ID, date(t, "2026-11-05"), date(t, "2026-11-01")); err == nil {
		t.Fatal("expected CHECK constraint error for end before start")
	}
}

func TestWeekPostUpsert(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.LatestWeekPost(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LatestWeekPost(no posts) error = %v, want ErrNotFound", err)
	}
	if _, err := s.WeekPostByMessage(ctx, -100, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("WeekPostByMessage(unknown) error = %v, want ErrNotFound", err)
	}

	posted := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	post := func(text string, edited time.Time) WeekPost {
		return WeekPost{UserID: u.ID, ChatID: -100, MessageID: 1, Text: text, PostedAt: posted, EditedAt: edited}
	}
	save := func(p WeekPost) (WeekPost, bool) {
		t.Helper()
		saved, updated, err := s.SaveWeekPost(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return saved, updated
	}

	first, updated := save(post("v1", time.Time{}))
	if !updated {
		t.Fatal("new post not saved")
	}

	edit2 := posted.Add(2 * time.Hour)
	second, updated := save(post("v2", edit2))
	if !updated || second.ID != first.ID {
		t.Fatalf("edit: updated=%v id=%d, want true %d", updated, second.ID, first.ID)
	}

	// Старая правка и исходный пост пришли после свежей правки - текст не откатывается
	for _, stale := range []WeekPost{post("v1.5", posted.Add(time.Hour)), post("v1", time.Time{})} {
		current, updated := save(stale)
		if updated || current.Text != "v2" || !current.EditedAt.Equal(edit2) {
			t.Fatalf("stale %q: updated=%v current=%+v", stale.Text, updated, current)
		}
	}

	got, err := s.WeekPostByMessage(ctx, -100, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "v2" || !got.PostedAt.Equal(posted) || got.UserID != u.ID {
		t.Fatalf("WeekPostByMessage = %+v", got)
	}

	next, _ := save(WeekPost{UserID: u.ID, ChatID: -100, MessageID: 2, Text: "26.10", PostedAt: posted.Add(7 * 24 * time.Hour)})
	if got, _ := s.LatestWeekPost(ctx, u.ID); got.ID != next.ID {
		t.Fatalf("LatestWeekPost returned post %d, want %d", got.ID, next.ID)
	}
}

// Если завершить переход не удалось, прежняя карточка остаётся активной после перезапуска
func TestActiveWeekReplacementRollsBack(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	user, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	friday := ActiveWeekView{WeekStart: date(t, "2026-11-23"), MessageID: 10}
	if err := s.SaveActiveWeekView(ctx, user.ID, friday, WeekCardCleanup{}); err != nil {
		t.Fatal(err)
	}
	monday := ActiveWeekView{WeekStart: date(t, "2026-11-30"), MessageID: 11}
	missingArchive := WeekCardCleanup{MessageID: friday.MessageID, ArchivePostID: 999}
	if err := s.SaveActiveWeekView(ctx, user.ID, monday, missingArchive); err == nil {
		t.Fatal("replacement committed without the archive")
	}
	if active, err := s.ActiveWeekView(ctx, user.ID); err != nil || active != friday {
		t.Fatalf("active after rollback = %+v, %v", active, err)
	}
	if pending, err := s.PendingWeekCards(ctx, user.ID); err != nil || len(pending) != 0 {
		t.Fatalf("cleanup after rollback = %+v, %v", pending, err)
	}
}

func TestSubmissions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	sub := Submission{
		UserID: u.ID, IssueKey: "ABC-1", WorkDate: date(t, "2026-10-19"),
		Duration: 7*time.Hour + 30*time.Minute, Comment: "XYZ-1: ревью - 7ч 30м",
		WorklogID: 1234567, PeriodID: 123,
	}
	saved, err := s.SaveSubmission(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveSubmission(ctx, sub); err == nil {
		t.Fatal("expected UNIQUE error for the same issue and date")
	}

	other := sub
	other.IssueKey = "ABC-2"
	other.Duration = 30 * time.Minute
	if _, err := s.SaveSubmission(ctx, other); err != nil {
		t.Fatalf("same date, other issue: %v", err)
	}

	later := sub
	later.WorkDate = date(t, "2026-10-27")
	if _, err := s.SaveSubmission(ctx, later); err != nil {
		t.Fatal(err)
	}

	got, err := s.SubmissionsBetween(ctx, u.ID, date(t, "2026-10-19"), date(t, "2026-10-23"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d submissions, want 2", len(got))
	}
	first := got[0]
	if first.ID != saved.ID || first.Duration != sub.Duration || first.Comment != sub.Comment ||
		!first.WorkDate.Equal(sub.WorkDate) || first.WorklogID != sub.WorklogID || first.PeriodID != sub.PeriodID {
		t.Fatalf("submission = %+v, want %+v", first, saved)
	}
	if first.Manual {
		t.Fatal("bot submission read back as manual")
	}
}

// Найденный в Jira worklog сохраняется без ID, а запись бота без ID схема не пропускает
func TestManualSubmissions(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	manual := Submission{UserID: u.ID, IssueKey: "ABC-1", WorkDate: date(t, "2026-11-09"), Duration: 6 * time.Hour, Manual: true}
	if _, err := s.SaveSubmission(ctx, manual); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Submission{
		{UserID: u.ID, IssueKey: "ABC-1", WorkDate: date(t, "2026-11-10"), Duration: time.Hour},
		{UserID: u.ID, IssueKey: "ABC-1", WorkDate: date(t, "2026-11-11"), Duration: time.Hour, WorklogID: 1},
		{UserID: u.ID, IssueKey: "ABC-1", WorkDate: date(t, "2026-11-12"), Duration: time.Hour, PeriodID: 1},
	} {
		if _, err := s.SaveSubmission(ctx, bad); err == nil {
			t.Errorf("bot submission without IDs accepted: %+v", bad)
		}
	}

	got, err := s.SubmissionsBetween(ctx, u.ID, date(t, "2026-11-09"), date(t, "2026-11-15"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Manual || got[0].WorklogID != 0 || got[0].PeriodID != 0 || got[0].Duration != 6*time.Hour {
		t.Fatalf("submissions = %+v", got)
	}
}

func TestPeriodApprovals(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	if ok, _ := s.PeriodRequested(ctx, u.ID, 123); ok {
		t.Fatal("period requested before marking")
	}
	for range 2 {
		if err := s.MarkPeriodRequested(ctx, u.ID, 123); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := s.PeriodRequested(ctx, u.ID, 123); !ok {
		t.Fatal("period not requested after marking")
	}
	if _, err := s.SaveSubmission(ctx, Submission{
		UserID: u.ID, IssueKey: "ABC-1", WorkDate: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC),
		Duration: 8 * time.Hour, WorklogID: 1, PeriodID: 123,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.PeriodRequested(ctx, u.ID, 123); err != nil || ok {
		t.Fatalf("new worklog kept the previous approval, requested = %v, err = %v", ok, err)
	}
}

func TestClaimNotification(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	d := date(t, "2026-10-20")

	if ok, err := s.ClaimNotification(ctx, u.ID, NotificationDaily, d); err != nil || !ok {
		t.Fatalf("first claim = %v, %v; want true", ok, err)
	}
	if ok, err := s.ClaimNotification(ctx, u.ID, NotificationDaily, d); err != nil || ok {
		t.Fatalf("second claim = %v, %v; want false", ok, err)
	}
	if ok, err := s.ClaimNotification(ctx, u.ID, NotificationWeekly, d); err != nil || !ok {
		t.Fatalf("other kind claim = %v, %v; want true", ok, err)
	}
	if _, err := s.ClaimNotification(ctx, u.ID, "monthly", d); err == nil {
		t.Fatal("expected CHECK constraint error for unknown kind")
	}

	if err := s.ReleaseNotification(ctx, u.ID, NotificationDaily, d); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.ClaimNotification(ctx, u.ID, NotificationDaily, d); err != nil || !ok {
		t.Fatalf("claim after release = %v, %v; want true", ok, err)
	}
}

func TestDeleteUserCascades(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimNotification(ctx, u.ID, NotificationDaily, date(t, "2026-10-20")); err != nil {
		t.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Settings(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("settings survived user deletion: %v", err)
	}
}

func TestSchemaRejectsMalformedValues(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	u, err := s.EnsureUser(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	insertSubmission := `INSERT INTO submissions (user_id, issue_key, work_date, duration_seconds, comment, worklog_id, period_id)
		VALUES (?, ?, ?, ?, 'x', ?, ?)`
	bad := []struct {
		name string
		sql  string
		args []any
	}{
		{"мусор вместо даты", insertSubmission, []any{u.ID, "ABC-1", "garbage", 60, 1, 1}},
		{"несуществующая дата", insertSubmission, []any{u.ID, "ABC-1", "2026-02-31", 60, 1, 1}},
		{"дата без ведущих нулей", insertSubmission, []any{u.ID, "ABC-1", "2026-2-3", 60, 1, 1}},
		{"кривой ключ задачи", insertSubmission, []any{u.ID, "abc-1; DROP", "2026-10-19", 60, 1, 1}},
		{"больше суток", insertSubmission, []any{u.ID, "ABC-1", "2026-10-19", 86401, 1, 1}},
		{"нулевой ID worklog'а", insertSubmission, []any{u.ID, "ABC-1", "2026-10-19", 60, 0, 1}},
		{"время не в UTC", `UPDATE user_settings SET paused_until = ? WHERE user_id = ?`, []any{"2026-10-19T10:00:00+07:00", u.ID}},
		{"время без секунд", `UPDATE week_posts SET edited_at = ?`, []any{"2026-10-19T10:00Z"}},
		{"кривая дата отпуска", `INSERT INTO vacations (user_id, start_date, end_date) VALUES (?, ?, ?)`, []any{u.ID, "27.10", "31.10"}},
	}
	if _, _, err := s.SaveWeekPost(ctx, WeekPost{UserID: u.ID, ChatID: -1, MessageID: 1, Text: "x", PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := s.db.ExecContext(ctx, tt.sql, tt.args...); err == nil {
				t.Fatal("schema accepted a malformed value")
			}
		})
	}

	// Корректные значения и NULL в необязательных полях проходят
	if _, err := s.db.ExecContext(ctx, insertSubmission, u.ID, "ABC_X-12", "2028-02-29", 86400, 1, 1); err != nil {
		t.Fatalf("valid submission rejected: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE user_settings SET paused_until = NULL WHERE user_id = ?`, u.ID); err != nil {
		t.Fatalf("NULL paused_until rejected: %v", err)
	}
}
