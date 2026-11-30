package notify

import (
	"context"
	"time"

	"github.com/devWaylander/auto-time-report/internal/calendar"
)

// deadlineToday возвращает дату отсечки, если сегодня последний рабочий день перед ней
// и на этой неделе ещё останутся рабочие дни после отсечки
func (n *Notifier) deadlineToday(ctx context.Context, today time.Time) time.Time {
	year, month, day := today.Date()
	cutoff := time.Date(year, month, 15, 0, 0, 0, 0, today.Location())
	if day > 15 {
		cutoff = time.Date(year, month+1, 0, 0, 0, 0, 0, today.Location())
	}
	friday := calendar.WeekStart(today).AddDate(0, 0, 4)
	for next := today.AddDate(0, 0, 1); !next.After(friday); next = next.AddDate(0, 0, 1) {
		kind, _ := n.cal.Day(ctx, next)
		if kind != calendar.Off {
			if next.After(cutoff) {
				return cutoff
			}
			break
		}
	}
	return time.Time{}
}
