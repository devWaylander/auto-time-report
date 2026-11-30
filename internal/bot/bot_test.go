package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/jira"
)

var tz = time.FixedZone("UTC+7", 7*60*60)

// fixedClock - "сейчас" для тестов: пятница 23.10.2026, полдень
func fixedClock() time.Time {
	return time.Date(2026, 10, 23, 12, 0, 0, 0, tz)
}

func day(m time.Month, d int) time.Time {
	return time.Date(2026, m, d, 0, 0, 0, 0, tz)
}

type weekdays struct{}

func (weekdays) Day(_ context.Context, date time.Time) (calendar.DayKind, error) {
	if wd := date.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return calendar.Off, nil
	}
	return calendar.Working, nil
}

func TestDescribeError(t *testing.T) {
	if got := describeError(corp.ErrBadPassphrase); !strings.Contains(got, "не подошла") {
		t.Errorf("bad passphrase: %s", got)
	}
	auth := fmt.Errorf("check: %w", jira.ErrAuth)
	if !isAuthError(auth) || !strings.Contains(describeError(auth), "/unlock") {
		t.Errorf("auth error: %s", describeError(auth))
	}
	if !isAuthError(corp.ErrVPNAuth) {
		t.Error("vpn auth error is not recognized")
	}
	if got := describeError(errors.New("<script>")); strings.Contains(got, "<script>") {
		t.Errorf("error text is not escaped: %s", got)
	}
}

func TestRenderOutcome(t *testing.T) {
	o := corp.Outcome{
		Worklogs: []corp.WorklogResult{
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 19), Duration: 8 * time.Hour}, Status: corp.StatusCreated},
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 20), Duration: 8 * time.Hour}, Status: corp.StatusFailed},
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 21), Duration: 8 * time.Hour}, Status: corp.StatusSkipped},
		},
		Approved:    []int64{228},
		CalendarURL: "https://jira.example.com/secure/WorklogPROWorklogCalendar!default.jspa",
	}
	text := renderOutcome(o, errors.New("boom"))
	for _, want := range []string{"Остановлено", "19.10 ABC-1 8ч - записано", "20.10 ABC-1 8ч - ошибка", "21.10 ABC-1 8ч - очередь не дошла", "Период 228"} {
		if !strings.Contains(text, want) {
			t.Errorf("outcome has no %q:\n%s", want, text)
		}
	}
}

func TestRedact(t *testing.T) {
	b := &Bot{cfg: Config{Token: "123:secret-token"}}
	got := b.redact(`Post "https://api.telegram.org/bot123:secret-token/getUpdates": EOF`)
	if strings.Contains(got, "secret-token") {
		t.Fatalf("token leaked: %s", got)
	}
}

func TestWeekStart(t *testing.T) {
	for d, want := range map[time.Time]time.Time{
		day(10, 19): day(10, 19),
		day(10, 23): day(10, 19),
		day(10, 25): day(10, 19),
		day(10, 26): day(10, 26),
	} {
		if got := calendar.WeekStart(d); !got.Equal(want) {
			t.Errorf("weekStart(%s) = %s, want %s", d.Format("02.01"), got.Format("02.01"), want.Format("02.01"))
		}
	}
}

func TestRefusal(t *testing.T) {
	b := &Bot{clock: fixedClock}
	if r := b.refusalLocked(); r != "" {
		t.Fatalf("unexpected refusal: %s", r)
	}
	for range maxAttemptsPerHour {
		b.attempts = append(b.attempts, b.clock())
	}
	if b.refusalLocked() == "" {
		t.Fatal("no refusal after too many attempts")
	}
	b.attempts = []time.Time{b.clock().Add(-2 * time.Hour)}
	if r := b.refusalLocked(); r != "" || len(b.attempts) != 0 {
		t.Fatalf("old attempts not pruned: %q %v", r, b.attempts)
	}
	b.locked = true
	if !strings.Contains(b.refusalLocked(), "/unlock") {
		t.Fatal("no refusal while locked")
	}
}

// Под ошибками в посте - кнопка на сам пост, ссылка в тексте не нужна
// День, где в Jira не то, что в посте, помечен и показывает время из Jira, в том числе если запись из
// поста пропала
// День с двумя задачами, одна уже в Jira: день помечен как записанный частично, к записи - вторая
