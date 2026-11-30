package weekcard

import (
	"strings"
	"testing"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
)

func TestRenderShortfall(t *testing.T) {
	text := (Preview{
		Days: []Day{
			{Date: day(10, 19), Kind: calendar.Working, Total: 8 * time.Hour, Worklogs: 1},
			{Date: day(10, 20), Kind: calendar.Working, Total: 6 * time.Hour, Worklogs: 1},
			{Date: day(10, 21), Kind: calendar.Working, Total: 2 * time.Hour, Worklogs: 1, Vacation: true},
			{Date: day(10, 23), Kind: calendar.Short, Total: 6*time.Hour + 30*time.Minute, Worklogs: 1},
			{Date: day(10, 24), Kind: calendar.Off, Total: 2 * time.Hour, Worklogs: 1},
		},
		Pending: 1,
	}).Render()
	for _, want := range []string{
		"<tr><td>Пн 19.10</td><td>8ч</td><td>🔹</td></tr>",
		"<tr><td>Вт 20.10</td><td>6ч</td><td>🔹 норма 8ч</td></tr>",
		"<tr><td>Ср 21.10</td><td>2ч</td><td>🔹</td></tr>",
		"<tr><td>Пт 23.10</td><td>6ч 30м</td><td>🔹 норма 7ч · сокращённый</td></tr>",
		"<tr><td>Сб 24.10</td><td>2ч</td><td>🔹 выходной</td></tr>",
		"⚠️ Недобор: Вт-2ч, Пт-30м\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("preview has no %q:\n%s", want, text)
		}
	}
}

// Если превью захватывает две недели, "Пн" неоднозначен: в недоборе к дню недели добавляется дата
func TestRenderShortfallTwoWeeks(t *testing.T) {
	text := (Preview{Days: []Day{
		{Date: day(10, 23), Kind: calendar.Working, Total: 7 * time.Hour, Worklogs: 1},
		{Date: day(10, 26), Kind: calendar.Working, Total: 6 * time.Hour, Worklogs: 1},
	}}).Render()
	if !strings.Contains(text, "⚠️ Недобор: Пт 23.10-1ч, Пн 26.10-2ч\n") {
		t.Errorf("two-week shortfall:\n%s", text)
	}
}

// Сегодняшний день с записями, ещё не в Jira, помечен карандашом: он ещё дописывается
func TestRenderTodayPencil(t *testing.T) {
	text := (Preview{Today: day(10, 21), Pending: 2, Days: []Day{
		{Date: day(10, 20), Kind: calendar.Working, Total: 8 * time.Hour, Worklogs: 1},
		{Date: day(10, 21), Kind: calendar.Working, Total: 8 * time.Hour, Worklogs: 1},
		{Date: day(10, 22), Kind: calendar.Working},
	}}).Render()
	for _, want := range []string{"<tr><td>Вт 20.10</td><td>8ч</td><td>🔹</td></tr>", "<tr><td>Ср 21.10</td><td>8ч</td><td>✏️ сегодня</td></tr>", "<tr><td>Чт 22.10</td><td></td><td>▫️</td></tr></table></blockquote>"} {
		if !strings.Contains(text, want) {
			t.Errorf("preview has no %q:\n%s", want, text)
		}
	}
}

func day(m time.Month, d int) time.Time {
	return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC)
}
