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
)

func TestUnclosedWeekBlocksNextUntilApproval(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("next post present=%v", staged), func(t *testing.T) {
			ctx := context.Background()
			closed := make(chan struct{}, 1)
			b, tg, runner, st := newTelegramBot(t, func(c *Config) { c.WeekClosed = closed })
			old := channelPost("19.10\nРабота - 8ч\n20.10\nРабота - 8ч\n21.10\nРабота - 8ч\n22.10\nРабота - 8ч", day(10, 19))
			deliverPost(ctx, b, old, false)
			if err := b.Weeks.WeeklyPreview(ctx); err != nil {
				t.Fatal(err)
			}
			friday := activeView(t, b)
			tg.take()
			monday := day(10, 26)
			b.clock = func() time.Time { return monday }
			tick := func(at time.Time) {
				t.Helper()
				n := notify.New(st, weekdays{}, b.Weeks, b.cfg.Location, b.userID, b.cfg.DefaultIssue)
				if err := n.Tick(ctx, at); err != nil {
					t.Fatal(err)
				}
			}
			if staged {
				next := bareChannelPost("26.10", monday)
				deliverPost(ctx, b, next, false)
				deliverPost(ctx, b, edit(next, "26.10\nНовая задача - 7ч", monday.Add(time.Hour)), true)
			}
			tick(monday.Add(18 * time.Hour))
			if calls := tg.take(); len(calls) != 0 {
				t.Fatalf("early reminder: %+v", calls)
			}
			tick(monday.Add(20 * time.Hour))
			calls := tg.take()
			if activeView(t, b).MessageID != friday.MessageID || !strings.Contains(lastParam(calls, "sendMessage", "text"), "не закрыта в Jira") ||
				countMethod(calls, "sendMessage") != 1 || lastParam(calls, "editMessageText", "message_id") != strconv.Itoa(friday.MessageID) {
				t.Fatalf("missing Friday card and separate reminder: %+v", calls)
			}
			tick(monday.Add(21 * time.Hour))
			if calls := tg.take(); len(calls) != 0 {
				t.Fatalf("duplicate reminder or premature preview: %+v", calls)
			}
			var err error
			b, err = New(b.cfg, st, weekdays{}, runner, b.userID)
			if err != nil {
				t.Fatal(err)
			}
			b.clock = func() time.Time { return monday }
			tg.take()
			filled := edit(old, old.Text+"\n23.10\nРабота - 8ч", monday)
			deliverPost(ctx, b, filled, true)
			calls = tg.take()
			if activeView(t, b).MessageID != friday.MessageID || !strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "Записать и на проверку") {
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
				if label == "✍️ Записать" && (activeView(t, b).PostID != friday.PostID || len(closed) != 0) {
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
				if !strings.Contains(lastParam(calls, "sendRichMessage", "text"), "Итого: 7ч") || activeView(t, b).PostID == friday.PostID || activeView(t, b).PostID == 0 {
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
	deliverPost(ctx, b, old, false)
	if err := b.Weeks.WeeklyPreview(ctx); err != nil {
		t.Fatal(err)
	}
	friday := activeView(t, b)
	saveClosedWeek(t, b, old)
	tg.take()
	monday := day(10, 26).Add(21 * time.Hour)
	b.clock = func() time.Time { return monday }
	tick := func() error {
		return notify.New(st, weekdays{}, b.Weeks, b.cfg.Location, b.userID, b.cfg.DefaultIssue).Tick(ctx, monday)
	}
	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	if err := tick(); err == nil || activeView(t, b) != friday || countMethod(tg.take(), "deleteMessage") != 0 {
		t.Fatalf("failed delivery lost Friday: %+v, %v", activeView(t, b), err)
	}
	tg.mu.Lock()
	tg.sendsFail = false
	tg.temporaryFailure = "editMessageText"
	tg.mu.Unlock()
	if err := tick(); err != nil {
		t.Fatal(err)
	}
	active := activeView(t, b)
	if active.MessageID == friday.MessageID || countMethod(tg.take(), "sendMessage") != 1 {
		t.Fatal("missing Monday reminder")
	}
	pending, err := st.PendingWeekCards(ctx, b.userID)
	if err != nil || len(pending) != 1 || pending[0].MessageID != friday.MessageID {
		t.Fatalf("lost pending archive: %+v %v", pending, err)
	}
	b, err = New(b.cfg, st, weekdays{}, runner, b.userID)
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
	if !inPlace(calls, strconv.Itoa(friday.MessageID), "Сохранённый итог") || activeView(t, b).MessageID != active.MessageID {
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
