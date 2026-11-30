package week

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/parser"
	"github.com/devWaylander/auto-time-report/internal/store"
	"github.com/devWaylander/auto-time-report/internal/store/storetest"
)

var tz = time.FixedZone("UTC+7", 7*60*60)

// fixedClock - "сейчас" для тестов: пятница 23.10.2026, полдень
func fixedClock() time.Time {
	return time.Date(2026, 10, 23, 12, 0, 0, 0, tz)
}

func day(m time.Month, d int) time.Time {
	return time.Date(2026, m, d, 0, 0, 0, 0, tz)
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

func newTestWeek(t *testing.T, cal fakeCalendar) (*Service, *store.Store) {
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
	service, err := New(Config{DefaultIssue: "ABC-1", ChannelID: -100}, st, u.ID, cal, &chat.Client{}, fixedClock)
	if err != nil {
		t.Fatal(err)
	}
	return service, st
}

func TestSubmitDataRoundTrip(t *testing.T) {
	markup := previewKeyboard(previewKeys{Submit: true, PostID: 17, Hash: hashText("post"), Pending: 2, Filled: true})
	for i, approve := range []bool{false, true} {
		data := markup.InlineKeyboard[0][i].CallbackData
		if len(data) > 64 {
			t.Fatalf("callback data %q exceeds Telegram's 64 bytes", data)
		}
		postID, hash, gotApprove, err := parseSubmitData(data)
		if err != nil {
			t.Fatal(err)
		}
		if postID != 17 || hash != hashText("post") || gotApprove != approve {
			t.Fatalf("parsed %d %s %v from %q", postID, hash, gotApprove, data)
		}
	}
	for _, bad := range []string{"s:", "s:abc:hash:1", "s:1:hash:2", "s:1:hash"} {
		if _, _, _, err := parseSubmitData(bad); err == nil {
			t.Errorf("parseSubmitData(%q) accepted", bad)
		}
	}
}

func TestPreviewKeyboard(t *testing.T) {
	data := func(m models.ReplyMarkup) [][]string {
		var rows [][]string
		for _, row := range m.(models.InlineKeyboardMarkup).InlineKeyboard {
			var r []string
			for _, btn := range row {
				if btn.URL != "" {
					r = append(r, "url")
					continue
				}
				r = append(r, btn.CallbackData)
			}
			rows = append(rows, r)
		}
		return rows
	}
	for _, tc := range []struct {
		name                string
		submit              bool
		pending, unapproved int
		filled              bool
		url                 string
		want                string
	}{
		{"status, nothing to do", false, 0, 0, true, "u", "[[v:status url]]"},
		{"status, no post link", false, 0, 0, true, "", "[[v:status]]"},
		{"status, something to send", false, 2, 0, true, "u", "[[v:submit] [v:status url]]"},
		{"status, something to send, week not filled", false, 2, 0, false, "u", "[[v:submit] [v:status url]]"},
		{"status, only approval", false, 0, 1, true, "u", "[[v:submit] [v:status url]]"},
		{"status, only approval, week not filled", false, 0, 1, false, "u", "[[v:status url]]"},
		{"submit, nothing to do", true, 0, 0, true, "u", "[[v:submit url x]]"},
		{"submit, only approval", true, 0, 1, true, "u", "[[s:1:h:1] [v:submit url x]]"},
		{"submit, only approval, week not filled", true, 0, 1, false, "u", "[[v:submit url x]]"},
		{"submit, worklogs", true, 2, 0, true, "u", "[[s:1:h:0 s:1:h:1] [v:submit url x]]"},
		{"submit, worklogs, week not filled", true, 2, 1, false, "", "[[s:1:h:0] [v:submit x]]"},
	} {
		keys := previewKeys{Submit: tc.submit, PostID: 1, Hash: "h", PostURL: tc.url, Pending: tc.pending, Unapproved: tc.unapproved, Filled: tc.filled}
		if got := fmt.Sprint(data(previewKeyboard(keys))); got != tc.want {
			t.Errorf("%s: keyboard = %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := fmt.Sprint(data(StatusKeyboard("u"))); got != "[[v:new url]]" {
		t.Errorf("status keyboard = %s", got)
	}
	if got := fmt.Sprint(data(StatusKeyboard(""))); got != "[[v:new]]" {
		t.Errorf("status keyboard without post = %s", got)
	}
}

func TestPreviewInputAndRender(t *testing.T) {
	b, st := newTestWeek(t, fakeCalendar{"2026-10-23": calendar.Short})
	ctx := context.Background()

	// Понедельник и вторник, во вторник две задачи; понедельник уже записан
	post := "19.10\nРабота - 8ч\n\n20.10\nДело <b>важное</b> - 6ч\n\nABC-2\n20.10\nСозвон - 2ч"
	saved, _, err := st.SaveWeekPost(ctx, store.WeekPost{UserID: b.userID, ChatID: -1001234567890, MessageID: 1, Text: post, PostedAt: day(10, 19)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSubmission(ctx, store.Submission{
		UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, 19),
		Duration: 8 * time.Hour, Comment: "x", WorklogID: 1, PeriodID: 228,
	}); err != nil {
		t.Fatal(err)
	}

	w, err := b.loadWeek(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(w.pendingWorklogs()); got != 2 {
		t.Fatalf("pending worklogs = %d, want 2", got)
	}
	if len(w.unapproved) != 1 || w.unapproved[0] != 228 {
		t.Fatalf("unapproved = %v, want [228]", w.unapproved)
	}

	in := b.previewInput(ctx, w)
	// Пн-Пт рабочие, пятница сокращённая: 8*4 + 7
	if in.Norm != 39*time.Hour || in.Total != 16*time.Hour {
		t.Fatalf("norm %v total %v", in.Norm, in.Total)
	}
	if len(in.Days) != 5 {
		t.Fatalf("days = %d, want 5 working days", len(in.Days))
	}
	if in.Pending != 2 || in.Unapproved != 1 || !in.Unfilled {
		t.Fatalf("pending %d unapproved %d unfilled %v", in.Pending, in.Unapproved, in.Unfilled)
	}

	text := in.Render()
	if n := strings.Count(text, "сегодня"); n != 1 {
		t.Errorf("today is marked %d times:\n%s", n, text)
	}
	for _, want := range []string{
		"<b>Неделя 19.10-23.10.2026</b>\n<blockquote><table compact><tr><td>Пн 19.10</td><td>8ч</td><td>☑️</td></tr>",
		"<tr><td>Вт 20.10</td><td>8ч</td><td>🔹</td></tr><tr><td colspan=\"3\">↳ ABC-1 6ч, ABC-2 2ч</td></tr>",
		"<tr><td>Ср 21.10</td><td></td><td>▫️</td></tr>",
		"<tr><td>Пт 23.10</td><td></td><td>▫️ сокращённый · сегодня</td></tr></table></blockquote>\n<b>Итого: 16ч</b> из 39ч по норме (не хватает 23ч)",
		"К записи в Jira: 2",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("preview has no %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "<b>важное</b>") {
		t.Error("post text must not leak into the preview as HTML")
	}
}

func TestPreviewApprovalWaitsForFilledWeek(t *testing.T) {
	b, st := newTestWeek(t, nil)
	ctx := context.Background()

	// Сегодня пятница 23.10: Пн-Чт записаны, пятница пустая
	post := "19.10\nРабота - 8ч\n\n20.10\nРабота - 8ч\n\n21.10\nРабота - 8ч\n\n22.10\nРабота - 8ч\n\n23.10"
	saved, _, err := st.SaveWeekPost(ctx, store.WeekPost{UserID: b.userID, ChatID: -100, MessageID: 1, Text: post, PostedAt: day(10, 19)})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if _, err := st.SaveSubmission(ctx, store.Submission{
			UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, 19+i),
			Duration: 8 * time.Hour, Comment: "x", WorklogID: int64(i + 1), PeriodID: 228,
		}); err != nil {
			t.Fatal(err)
		}
	}

	status, markup := b.buildPreview(ctx, false)
	if !strings.Contains(status, "✅ В Jira есть всё из поста") || strings.Contains(status, "проверку") {
		t.Errorf("unfilled week must not be offered for approval:\n%s", status)
	}
	if got := len(markup.(models.InlineKeyboardMarkup).InlineKeyboard[0]); got != 1 {
		t.Errorf("status keyboard has %d buttons, want only refresh", got)
	}
	submit, markup := b.buildPreview(ctx, true)
	if !strings.Contains(submit, "✅ В Jira есть всё из поста\n\nНа проверку после заполнения всех рабочих дней") {
		t.Errorf("submit preview does not explain the missing approval:\n%s", submit)
	}
	if rows := markup.(models.InlineKeyboardMarkup).InlineKeyboard; len(rows) != 1 {
		t.Errorf("submit keyboard = %v, want only refresh and hide", rows)
	}

	// Пятница в отпуске - неделя заполнена
	if _, err := st.AddVacation(ctx, b.userID, day(10, 23), day(10, 23)); err != nil {
		t.Fatal(err)
	}
	status, markup = b.buildPreview(ctx, false)
	if !strings.Contains(status, "Неделя заполнена, можно отправить на проверку") || strings.Contains(status, "Нет записей") {
		t.Errorf("vacation day must count as filled:\n%s", status)
	}
	if rows := markup.(models.InlineKeyboardMarkup).InlineKeyboard; len(rows) != 2 || rows[0][0].CallbackData != viewSubmit {
		t.Errorf("status keyboard = %v, want submit above refresh", rows)
	}
}

func TestChangedSubmitted(t *testing.T) {
	b, st := newTestWeek(t, nil)
	ctx := context.Background()
	for _, s := range []store.Submission{
		{UserID: b.userID, IssueKey: "ABC-1", WorkDate: day(10, 19), Duration: 8 * time.Hour, Comment: "x", WorklogID: 1, PeriodID: 1},
		{UserID: b.userID, IssueKey: "ABC-1", WorkDate: day(10, 20), Duration: 8 * time.Hour, Comment: "x", WorklogID: 2, PeriodID: 1},
	} {
		if _, err := st.SaveSubmission(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	report, err := parseAt("19.10\nРабота - 7ч\n\n21.10\nРабота - 8ч", time.Date(2026, 10, 21, 12, 0, 0, 0, tz))
	if err != nil {
		t.Fatal(err)
	}
	warning, err := b.changedSubmitted(ctx, report)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warning, "19.10 ABC-1: в Jira 8ч, в посте теперь 7ч") {
		t.Errorf("no warning about changed day:\n%s", warning)
	}
	// 20.10 записан в Jira, а из поста пропал
	if !strings.Contains(warning, "20.10 ABC-1: в Jira 8ч, а из поста запись пропала") {
		t.Errorf("no warning about removed day:\n%s", warning)
	}
}

func TestFormatParseErrorsEscapes(t *testing.T) {
	got := formatParseErrors(errors.New("строка 1: <b>x</b>\nстрока 2: y"))
	if strings.Contains(got, "<b>") || strings.Count(got, "• ") != 2 {
		t.Fatalf("formatParseErrors = %q", got)
	}
}

func parseAt(text string, now time.Time) (parser.Report, error) {
	return parser.Parse(text, "ABC-1", now)
}

func TestPostURL(t *testing.T) {
	for _, tc := range []struct {
		chat, msg int64
		want      string
	}{
		{-1001234567890, 42, "https://t.me/c/1234567890/42"},
		{-1234567, 42, ""}, // обычная группа, не канал
		{123, 42, ""},      // личка
		{-100, 42, ""},
		{-1001234567890, 0, ""},
	} {
		if got := postURL(tc.chat, tc.msg); got != tc.want {
			t.Errorf("postURL(%d, %d) = %q, want %q", tc.chat, tc.msg, got, tc.want)
		}
	}
}

// Под ошибками в посте - кнопка на сам пост, ссылка в тексте не нужна
func TestPreviewErrorsHavePostButton(t *testing.T) {
	b, st := newTestWeek(t, nil)
	ctx := context.Background()
	if _, _, err := st.SaveWeekPost(ctx, store.WeekPost{UserID: b.userID, ChatID: -1001234567890, MessageID: 7, Text: "19.10\nРабота", PostedAt: day(10, 19)}); err != nil {
		t.Fatal(err)
	}
	text, markup := b.buildPreview(ctx, false)
	if !strings.HasPrefix(text, "⚠️ В посте недели ошибки:\n") || strings.Contains(text, "<a ") {
		t.Errorf("errors text:\n%s", text)
	}
	rows := markup.(models.InlineKeyboardMarkup).InlineKeyboard
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][1].URL != "https://t.me/c/1234567890/7" {
		t.Errorf("errors keyboard = %+v, want refresh and post", rows)
	}
}

// День, где в Jira не то, что в посте, помечен и показывает время из Jira, в том числе если запись из
// поста пропала
func TestPreviewShowsJiraMismatch(t *testing.T) {
	b, st := newTestWeek(t, nil)
	ctx := context.Background()
	post := "19.10\nРабота - 8ч\n\n20.10\nРабота - 7ч"
	saved, _, err := st.SaveWeekPost(ctx, store.WeekPost{UserID: b.userID, ChatID: -100, MessageID: 1, Text: post, PostedAt: day(10, 19)})
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range []int{19, 20, 21} {
		if _, err := st.SaveSubmission(ctx, store.Submission{
			UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, d),
			Duration: 8 * time.Hour, Comment: "x", WorklogID: int64(i + 1), PeriodID: 228,
		}); err != nil {
			t.Fatal(err)
		}
	}
	text, _ := b.buildPreview(ctx, false)
	for _, want := range []string{
		"<tr><td>Пн 19.10</td><td>8ч</td><td>☑️</td></tr>",
		"<tr><td>Вт 20.10</td><td>7ч</td><td>⚠️ норма 8ч · в Jira 8ч</td></tr>",
		"<tr><td>Ср 21.10</td><td></td><td>⚠️ в Jira 8ч</td></tr>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("preview has no %q:\n%s", want, text)
		}
	}
}

// День с двумя задачами, одна уже в Jira: день помечен как записанный частично, к записи - вторая
func TestPreviewPartialDay(t *testing.T) {
	b, st := newTestWeek(t, nil)
	ctx := context.Background()
	post := "20.10\nРабота - 6ч\n\nXYZ-101\n20.10\nСозвон - 2ч"
	saved, _, err := st.SaveWeekPost(ctx, store.WeekPost{UserID: b.userID, ChatID: -100, MessageID: 1, Text: post, PostedAt: day(10, 20)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSubmission(ctx, store.Submission{
		UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, 20),
		Duration: 6 * time.Hour, Comment: "x", WorklogID: 1, PeriodID: 228,
	}); err != nil {
		t.Fatal(err)
	}
	text, _ := b.buildPreview(ctx, false)
	for _, want := range []string{"<tr><td>Вт 20.10</td><td>8ч</td><td>🔸</td></tr>", "ABC-1 6ч, XYZ-101 2ч", "К записи в Jira: 1"} {
		if !strings.Contains(text, want) {
			t.Errorf("preview has no %q:\n%s", want, text)
		}
	}
}

func (b *Service) buildPreview(ctx context.Context, submit bool) (string, models.ReplyMarkup) {
	w, err := b.loadWeek(ctx)
	v := b.viewOf(ctx, w, err, submit, "")
	return v.text, v.markup
}
