// Package weekcard формирует недельные карточки для чата и Mini App
package weekcard

import (
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/parser"
)

// Day - строка превью за один день
type Day struct {
	Date      time.Time
	Kind      calendar.DayKind
	Total     time.Duration
	Issues    []string // "ABC-1 6ч", если задач за день больше одной
	Submitted int      // сколько worklog'ов дня уже в Jira
	Manual    int      // из них найдено в Jira, но поставлено не ботом
	Worklogs  int
	Vacation  bool          // рабочий день в отпуске из /vacation
	InJira    time.Duration // сколько за день записано в Jira
	Mismatch  bool          // в Jira не то, что в посте: время другое или запись из поста пропала
}

// shortfall - сколько не хватает до нормы дня; ноль - день пустой, в отпуске или норма набрана
func (d Day) shortfall() time.Duration {
	if d.Total == 0 || d.Vacation || d.Total >= d.Kind.Norm() {
		return 0
	}
	return d.Kind.Norm() - d.Total
}

// Preview содержит данные, по которым строятся статус и итог недели
type Preview struct {
	Days         []Day
	Total        time.Duration
	Norm         time.Duration
	Missing      []time.Time
	Unfilled     bool // есть рабочие дни без записей, в том числе будущие: на проверку рано
	Pending      int
	Unapproved   int
	Requested    bool // есть подтверждение отправки для каждой недели в посте
	Mismatch     bool
	CalendarDown bool
	Today        time.Time
	Submit       bool // превью с кнопками отправки
}

// Complete сообщает, все ли рабочие дни записаны и отправлены на проверку
func (in Preview) Complete() bool {
	return in.Pending == 0 && !in.Unfilled && !in.Mismatch && !in.CalendarDown && in.Requested
}

// Render собирает текст карточки, который также сохраняется в архиве
func (in Preview) Render() string {
	var b strings.Builder
	first, last := in.Days[0].Date, in.Days[len(in.Days)-1].Date
	fmt.Fprintf(&b, "<b>Неделя %s-%s</b>\n", first.Format("02.01"), last.Format("02.01.2006"))

	b.WriteString(weekDaysOpen)
	for _, d := range in.Days {
		mark := "▫️"
		switch {
		case d.Mismatch:
			mark = "⚠️"
		case d.Worklogs > 0 && d.Submitted == d.Worklogs:
			mark = "☑️"
		case d.Submitted > 0:
			mark = "🔸"
		case d.Worklogs > 0 && d.Date.Equal(in.Today):
			// Сегодняшний день ещё дописывается
			mark = "✏️"
		case d.Worklogs > 0:
			mark = "🔹"
		}
		var notes []string
		if d.shortfall() > 0 {
			notes = append(notes, "норма "+parser.FormatDuration(d.Kind.Norm()))
		}
		switch {
		case d.Kind == calendar.Off && d.Total > 0:
			notes = append(notes, "выходной")
		case d.Kind == calendar.Short:
			notes = append(notes, "сокращённый")
		}
		if d.Manual > 0 {
			notes = append(notes, "вручную")
		}
		if d.Mismatch {
			notes = append(notes, "в Jira "+parser.FormatDuration(d.InJira))
		}
		if d.Date.Equal(in.Today) {
			notes = append(notes, "сегодня")
		}
		date := calendar.ShortWeekday(d.Date.Weekday()) + " " + d.Date.Format("02.01")
		var total string
		if d.Total > 0 {
			total = parser.FormatDuration(d.Total)
		}
		if len(notes) > 0 {
			mark += " " + strings.Join(notes, " · ")
		}
		b.WriteString(renderDayRow(date, total, mark))
		if len(d.Issues) > 0 {
			b.WriteString(renderDayIssues(html.EscapeString(strings.Join(d.Issues, ", "))))
		}
	}
	b.WriteString(weekDaysClose + "\n")

	fmt.Fprintf(&b, "<b>Итого: %s</b> из %s по норме", parser.FormatDuration(in.Total), parser.FormatDuration(in.Norm))
	switch {
	case in.Total < in.Norm:
		fmt.Fprintf(&b, " (не хватает %s)", parser.FormatDuration(in.Norm-in.Total))
	case in.Total > in.Norm:
		fmt.Fprintf(&b, " (переработка %s)", parser.FormatDuration(in.Total-in.Norm))
	}
	b.WriteString("\n")

	if len(in.Missing) > 0 {
		days := make([]string, len(in.Missing))
		for i, d := range in.Missing {
			days[i] = d.Format("02.01")
		}
		fmt.Fprintf(&b, "⚠️ Нет записей за рабочие дни: %s\n", strings.Join(days, ", "))
	}
	// Внутри одной недели хватает дня недели; если превью шире, к нему добавляется дата
	oneWeek := calendar.WeekStart(first).Equal(calendar.WeekStart(last))
	var short []string
	for _, d := range in.Days {
		if s := d.shortfall(); s > 0 {
			label := calendar.ShortWeekday(d.Date.Weekday())
			if !oneWeek {
				label += " " + d.Date.Format("02.01")
			}
			short = append(short, label+"-"+parser.FormatDuration(s))
		}
	}
	if len(short) > 0 {
		fmt.Fprintf(&b, "⚠️ Недобор: %s\n", strings.Join(short, ", "))
	}
	if in.CalendarDown {
		b.WriteString("⚠️ Производственный календарь недоступен, норма посчитана по пятидневке\n")
	}

	switch {
	case in.Pending > 0:
		fmt.Fprintf(&b, "\nК записи в Jira: %d", in.Pending)
	case in.Mismatch:
		b.WriteString("\n⚠️ Есть расхождения с Jira")
	case in.Complete():
		b.WriteString("\n✅ Всё записано и отправлено на проверку")
	case in.Unfilled:
		b.WriteString("\n✅ В Jira есть всё из поста")
	case in.Unapproved > 0:
		b.WriteString("\nНеделя заполнена, можно отправить на проверку")
	default:
		b.WriteString("\n✅ В Jira есть всё из поста")
	}
	if in.Submit && in.Unfilled && (in.Pending > 0 || in.Unapproved > 0) {
		b.WriteString("\nНа проверку после заполнения всех рабочих дней")
	}
	return b.String()
}
