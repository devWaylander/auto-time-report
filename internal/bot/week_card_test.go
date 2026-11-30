package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/notify"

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
		{"missing post after open week", missingPostReminder, friday, monday, false, sendCard},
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

func TestUnclosedWeekBlocksNextUntilApproval(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("next post present=%v", staged), func(t *testing.T) {
			ctx := context.Background()
			b, tg, runner, st := newTelegramBot(t)
			closed := make(chan struct{}, 1)
			b.cfg.WeekClosed = closed
			old := channelPost("19.10\nРабота - 8ч\n20.10\nРабота - 8ч\n21.10\nРабота - 8ч\n22.10\nРабота - 8ч", day(10, 19))
			b.onChannelPost(ctx, old, false)
			if err := b.WeeklyPreview(ctx); err != nil {
				t.Fatal(err)
			}
			friday := b.active
			tg.take()
			monday := day(10, 26)
			b.clock = func() time.Time { return monday }
			tick := func(at time.Time) {
				t.Helper()
				n := notify.New(st, b.cal, b, b.cfg.Location, b.userID, b.cfg.DefaultIssue)
				if err := n.Tick(ctx, at); err != nil {
					t.Fatal(err)
				}
			}
			if staged {
				next := bareChannelPost("26.10", monday)
				b.onChannelPost(ctx, next, false)
				b.onChannelPost(ctx, edit(next, "26.10\nНовая задача - 7ч", monday.Add(time.Hour)), true)
			}
			tick(monday.Add(18 * time.Hour))
			if calls := tg.take(); len(calls) != 0 {
				t.Fatalf("early reminder: %+v", calls)
			}
			tick(monday.Add(20 * time.Hour))
			calls := tg.take()
			if b.active.MessageID != friday.MessageID || !strings.Contains(lastParam(calls, "sendMessage", "text"), "не закрыта в Jira") ||
				countMethod(calls, "sendMessage") != 1 || lastParam(calls, "editMessageText", "message_id") != strconv.Itoa(friday.MessageID) {
				t.Fatalf("missing Friday card and separate reminder: %+v", calls)
			}
			tick(monday.Add(21 * time.Hour))
			if calls := tg.take(); len(calls) != 0 {
				t.Fatalf("duplicate reminder or premature preview: %+v", calls)
			}
			var err error
			b, err = New(b.cfg, st, b.cal, runner, b.userID)
			if err != nil {
				t.Fatal(err)
			}
			b.clock = func() time.Time { return monday }
			tg.take()
			filled := edit(old, old.Text+"\n23.10\nРабота - 8ч", monday)
			b.onChannelPost(ctx, filled, true)
			calls = tg.take()
			if b.active.MessageID != friday.MessageID || !strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "Записать и на проверку") {
				t.Fatalf("corrected Friday preview: %+v", calls)
			}
			for _, label := range []string{"✍️ Записать", "📨 Отправить на проверку"} {
				data := buttonCallback(t, lastParam(calls, "editMessageText", "reply_markup"), label)
				if !staged && label == "📨 Отправить на проверку" {
					tg.mu.Lock()
					tg.temporaryFailure = "editMessageReplyMarkup"
					tg.mu.Unlock()
				}
				b.onCallback(ctx, &models.CallbackQuery{ID: "cb", From: models.User{ID: 42}, Data: data, Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: friday.MessageID}}})
				if b.pending == nil {
					t.Fatal("missing passphrase prompt")
				}
				b.onMessage(ctx, replyDM("test-passphrase", b.pending.promptID))
				calls = tg.take()
				if label == "✍️ Записать" && (b.active.PostID != friday.PostID || len(closed) != 0) {
					t.Fatal("worklogs alone released the week")
				}
			}
			if len(runner.jobs) != 2 || len(runner.jobs[0].Worklogs) != 5 || len(runner.jobs[1].Worklogs) != 0 || !runner.jobs[1].RequestApproval {
				t.Fatalf("wrong Jira jobs: %+v", runner.jobs)
			}
			archive, err := st.WeekArchive(ctx, b.userID, b.cfg.ChannelID, friday.PostID)
			if err != nil || archive.MessageID != friday.MessageID || !strings.Contains(archive.Text, "40ч") || len(closed) != 1 {
				t.Fatalf("archive=%+v, err=%v", archive, err)
			}
			tg.mu.Lock()
			tg.temporaryFailure = ""
			tg.mu.Unlock()
			tick(monday.Add(21 * time.Hour))
			calls = tg.take()
			if staged {
				if !strings.Contains(lastParam(calls, "sendRichMessage", "text"), "Итого: 7ч") || b.active.PostID == friday.PostID || b.active.PostID == 0 {
					t.Fatalf("deferred edit lost: %+v", calls)
				}
			} else if !strings.Contains(lastParam(calls, "sendMessage", "text"), noWeekPostText) ||
				!strings.Contains(lastParam(calls, "editMessageReplyMarkup", "reply_markup"), archiveButtonText) {
				t.Fatalf("missing due reminder or archive button retry: %+v", calls)
			}
			tick(monday.Add(22 * time.Hour))
			if calls := tg.take(); len(calls) != 0 {
				t.Fatalf("repeated transition: %+v", calls)
			}
		})
	}
}

func TestArchiveCleanupRetriesAfterRestart(t *testing.T) {
	ctx := context.Background()
	b, tg, runner, st := newTelegramBot(t)
	old := channelPost("23.10\nРабота - 8ч", day(10, 23))
	b.onChannelPost(ctx, old, false)
	if err := b.WeeklyPreview(ctx); err != nil {
		t.Fatal(err)
	}
	friday := b.active
	saveClosedWeek(t, b, old)
	tg.take()
	monday := day(10, 26).Add(21 * time.Hour)
	b.clock = func() time.Time { return monday }
	tick := func() error {
		return notify.New(st, b.cal, b, b.cfg.Location, b.userID, b.cfg.DefaultIssue).Tick(ctx, monday)
	}
	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	if err := tick(); err == nil || b.active != friday || countMethod(tg.take(), "deleteMessage") != 0 {
		t.Fatalf("failed delivery lost Friday: %+v, %v", b.active, err)
	}
	tg.mu.Lock()
	tg.sendsFail = false
	tg.temporaryFailure = "editMessageText"
	tg.mu.Unlock()
	if err := tick(); err != nil {
		t.Fatal(err)
	}
	active := b.active
	if active.MessageID == friday.MessageID || countMethod(tg.take(), "sendMessage") != 1 {
		t.Fatal("missing Monday reminder")
	}
	pending, err := st.PendingWeekCards(ctx, b.userID)
	if err != nil || len(pending) != 1 || pending[0].MessageID != friday.MessageID {
		t.Fatalf("lost pending archive: %+v %v", pending, err)
	}
	b, err = New(b.cfg, st, b.cal, runner, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.clock = func() time.Time { return monday }
	tg.mu.Lock()
	tg.temporaryFailure = ""
	tg.mu.Unlock()
	tg.take()
	if err := tick(); err != nil {
		t.Fatal(err)
	}
	calls := tg.take()
	if !inPlace(calls, strconv.Itoa(friday.MessageID), "Сохранённый итог") || b.active.MessageID != active.MessageID {
		t.Fatalf("archive retry touched Monday: %+v", calls)
	}
	if err := tick(); err != nil {
		t.Fatal(err)
	}
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("archive replayed twice: %+v", calls)
	}
}

func buttonCallback(t *testing.T, raw, label string) string {
	t.Helper()
	var markup models.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(raw), &markup); err != nil {
		t.Fatal(err)
	}
	for _, row := range markup.InlineKeyboard {
		for _, button := range row {
			if button.Text == label && button.CallbackData != "" {
				return button.CallbackData
			}
		}
	}
	t.Fatalf("button %q missing from %s", label, raw)
	return ""
}
