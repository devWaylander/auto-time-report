package bot

import (
	"testing"

	"github.com/devWaylander/auto-time-report/internal/store"
)

func TestWeekCardTransitions(t *testing.T) {
	empty := store.ActiveWeekView{}
	monday := store.ActiveWeekView{MessageID: 10, WeekStart: day(10, 26)}
	post := monday
	post.PostID = 1
	warning := post
	warning.Problems = "нет записей"
	friday := post
	friday.WeekStart = day(10, 19)
	weekly := monday
	weekly.Header = "Конец недели"

	for _, tc := range []struct {
		name      string
		event     cardEvent
		old, next store.ActiveWeekView
		closed    bool
		want      cardAction
	}{
		{"clean edit without preview", postChanged, empty, post, false, keepCard},
		{"first problem", postInvalid, empty, warning, false, sendCard},
		{"new warning", postChanged, post, warning, false, sendCard},
		{"same warning", postChanged, warning, warning, false, editCard},
		{"fixed post", postChanged, warning, post, false, editCard},
		{"waiting to parsed post", postChanged, monday, warning, false, editCard},
		{"waiting to invalid post", postInvalid, monday, warning, false, sendCard},
		{"status command", cardRequested, post, post, false, sendCard},
		{"refresh", cardRefreshed, post, post, false, editCard},
		{"weekly preview already sent", missingPostReminder, weekly, monday, false, keepCard},
		{"new post after open week", postChanged, friday, post, false, editCard},
		{"missing post after open week", missingPostReminder, friday, monday, false, replaceMissingPostCard},
		{"refresh after closed week", cardRefreshed, friday, monday, true, archiveAndReplace},
		{"new post after closed week", postChanged, friday, post, true, archiveAndReplace},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseCardAction(tc.event, tc.old, tc.next, tc.closed); got != tc.want {
				t.Fatalf("action = %v, want %v", got, tc.want)
			}
		})
	}
}
