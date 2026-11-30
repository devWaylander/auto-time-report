package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/notify"
	"github.com/devWaylander/auto-time-report/internal/store"
)

func TestRolloverPreservesClosedWeekAsArchive(t *testing.T) {
	for _, tc := range []struct {
		name            string
		publishNewPost  bool
		wantCurrentText string
	}{
		{name: "missing post reminder", wantCurrentText: noWeekPostText},
		{name: "new post before reminder", publishNewPost: true, wantCurrentText: "Неделя 26.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, tg, _, st := newTelegramBot(t, withLinkedChannel)
			ctx := context.Background()
			old := channelPost("23.10\nРабота - 8ч", day(10, 23))
			old.Chat.ID = b.cfg.ChannelID
			deliverPost(ctx, b, old, false)
			if err := b.Weeks.WeeklyPreview(ctx); err != nil {
				t.Fatal(err)
			}
			active := activeView(t, b)
			if active.PostID == 0 || active.MessageID == 0 {
				t.Fatalf("missing Friday preview: %+v", active)
			}
			const archivedText = "<b>Неделя 19.10-23.10.2026</b>\n<pre>Пн 19.10  8ч  ☑️</pre>\n" +
				"✅ Всё записано и отправлено на проверку"
			if err := st.SaveWeekArchive(ctx, active.PostID, archivedText); err != nil {
				t.Fatal(err)
			}
			tg.take()

			monday := day(10, 26)
			b.clock = func() time.Time { return monday }
			if tc.publishNewPost {
				next := channelPost("26.10\nРабота - 8ч", monday)
				next.Chat.ID = b.cfg.ChannelID
				deliverPost(ctx, b, next, false)
			} else if err := b.Weeks.DailyReminder(ctx, monday); err != nil {
				t.Fatal(err)
			}
			calls := tg.take()
			current := activeView(t, b)
			currentText := lastParam(calls, "sendMessage", "text") + lastParam(calls, "sendRichMessage", "text")
			if !strings.Contains(currentText, tc.wantCurrentText) || current.MessageID == active.MessageID ||
				current.WeekStart.Format(time.DateOnly) != monday.Format(time.DateOnly) {
				t.Fatalf("new week did not get its own message: active=%+v calls=%+v", current, calls)
			}
			if countMethod(calls, "deleteMessage") != 0 ||
				lastParam(calls, "editMessageText", "message_id") != strconv.Itoa(active.MessageID) ||
				!strings.Contains(lastParam(calls, "editMessageText", "text"), "Всё записано и отправлено на проверку") {
				t.Fatalf("Friday preview was not converted to the archived result: %+v", calls)
			}
			markup := lastParam(calls, "editMessageText", "reply_markup")
			if !strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", old.ID)) ||
				!strings.Contains(markup, "Скрыть") || strings.Contains(markup, "Обновить") {
				t.Fatalf("archive controls are incorrect: %s", markup)
			}
			archive, err := st.WeekArchive(ctx, b.userID, old.Chat.ID, active.PostID)
			if err != nil || archive.MessageID != active.MessageID || archive.Text != archivedText {
				t.Fatalf("archived message was not stored: %+v, %v", archive, err)
			}
		})
	}
}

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
			b = restartTestBot(t, b)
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
				pressButton(ctx, b, friday.MessageID, data)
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
	b, tg, _, st := newTelegramBot(t)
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
	b = restartTestBot(t, b)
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

func TestMissingCurrentWeekPost(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t, withLinkedChannel)
	ctx := context.Background()
	old := channelPost("23.10\nРабота - 8ч", day(10, 23))
	old.Chat.ID = b.cfg.ChannelID
	deliverPost(ctx, b, old, false)
	saveClosedWeek(t, b, old)
	tg.take()
	// Ссылка на последний принятый пост доступна и после перезапуска
	b = restartTestBot(t, b)
	b.clock = func() time.Time { return day(10, 26) }
	tg.take()
	tg.mu.Lock()
	tg.deletesFail = true
	tg.mu.Unlock()
	if err := b.Weeks.DailyReminder(ctx, day(b.now().Month(), b.now().Day())); err != nil {
		t.Fatal(err)
	}
	calls := tg.take()
	if text := lastParam(calls, "sendMessage", "text"); text != noWeekPostText {
		t.Fatalf("reminder = %q, want a missing current week post", text)
	}
	if markup := lastParam(calls, "sendMessage", "reply_markup"); !strings.Contains(markup, "В канал") ||
		!strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", old.ID)) || countMethod(calls, "getChat") != 0 {
		t.Fatalf("reminder does not link to the last known post: %+v", calls)
	}
	waiting := activeView(t, b)
	waitingID := strconv.Itoa(waiting.MessageID)
	pressButton(ctx, b, waiting.MessageID, buttonCallback(t, lastParam(calls, "sendMessage", "reply_markup"), "🔄 Обновить"))
	calls = tg.take()
	if text := lastParam(calls, "editMessageText", "text"); text != noWeekPostText || lastParam(calls, "editMessageText", "message_id") != waitingID {
		t.Fatalf("refreshed reminder: %+v", calls)
	}
	next := channelPost("26.10\nРабота - 8ч", day(10, 26))
	next.Chat.ID = old.Chat.ID
	deliverPost(ctx, b, next, false)
	calls = tg.take()
	if !inPlace(calls, waitingID, "Неделя 26.10") || liveID(t, b) != waitingID {
		t.Fatalf("waiting message was not converted to the new preview: %+v", calls)
	}
	if markup := lastParam(calls, "editMessageText", "reply_markup"); strings.Contains(markup, "В канал") ||
		!strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", next.ID)) {
		t.Fatalf("preview does not link to the current post: %s", markup)
	}
}

func TestDateStartsNewWeekPost(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t, withLinkedChannel)
	ctx := context.Background()
	b.clock = func() time.Time { return day(11, 13) }
	old := channelPost("09.11\nРевью кода - 8ч", day(11, 9))
	old.Chat.ID = b.cfg.ChannelID
	deliverPost(ctx, b, old, false)
	b.onMessage(ctx, dm("/status"))

	tg.take()
	saveClosedWeek(t, b, old)
	b.clock = func() time.Time { return day(11, 18) }

	for _, text := range []string{"Заметка о встрече\n16.11", "13.11\nРевью кода - 8ч\n16.11", "23.11"} {
		note := channelPost(text, day(11, 18))
		note.Chat.ID = old.Chat.ID
		deliverPost(ctx, b, note, false)
		if latestText(t, b) != old.Text || len(tg.take()) != 0 {
			t.Fatalf("the note %q replaced the week post", text)
		}
	}

	b.onMessage(ctx, dm("/status"))
	live := liveID(t, b)
	tg.take()
	next := channelPost("16.11", day(11, 18))
	next.Chat.ID = old.Chat.ID
	deliverPost(ctx, b, next, false)
	calls := tg.take()
	if latestText(t, b) != next.Text || !inPlace(calls, live, emptyWeekPostText) {
		t.Fatalf("the date did not start the current week post: %+v", calls)
	}
	if savedID := activeView(t, b).PostID; savedID == 0 {
		t.Fatal("the new post is not tracked")
	}

	// Второй пост той же недели не перехватывает уже начатый
	duplicate := channelPost("18.11\nРабота - 8ч", day(11, 18))
	duplicate.Chat.ID = old.Chat.ID
	deliverPost(ctx, b, duplicate, false)
	if latestText(t, b) != next.Text || len(tg.take()) != 0 {
		t.Fatal("another post replaced the current week")
	}

	b.onMessage(ctx, dm("/submit"))
	calls = tg.take()
	if text := lastParam(calls, "sendMessage", "text"); text != emptyWeekPostText ||
		strings.Contains(lastParam(calls, "sendMessage", "reply_markup"), `"callback_data":"`+"s:") {
		t.Fatalf("a post with just a date can be submitted: %+v", calls)
	}

	location := b.cfg.Location
	notifier := notify.New(b.store, weekdays{}, b.Weeks, location, b.userID, b.cfg.DefaultIssue)
	beforeReminder := time.Date(2026, 11, 18, 18, 59, 0, 0, location)
	if err := notifier.Tick(ctx, beforeReminder); err != nil {
		t.Fatal(err)
	}
	if messages := tg.sent(tg.take()); len(messages) != 0 {
		t.Fatalf("the reminder was sent early: %v", messages)
	}
	for _, offset := range []time.Duration{time.Minute, 2 * time.Minute} {
		if err := notifier.Tick(ctx, beforeReminder.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	calls = tg.take()
	if text := lastParam(calls, "sendMessage", "text"); countMethod(calls, "sendMessage") != 1 ||
		!strings.Contains(text, "отсутствуют записи за сегодня (ср 18.11)") {
		t.Fatalf("expected one daily reminder for the empty post: %+v", calls)
	}
	if markup := lastParam(calls, "sendMessage", "reply_markup"); !strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", next.ID)) {
		t.Fatalf("the reminder does not link to the post: %s", markup)
	}
}

func TestNextWeekPostAndLateFix(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()

	old := channelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, old, false)
	saveClosedWeek(t, b, old)
	b.clock = func() time.Time { return day(10, 28) }
	// Правка прошлой недели с новой датой не переводит старый пост в текущую неделю
	deliverPost(ctx, b, edit(old, "19.10\nРабота - 8ч\n\n26.10\nСозвон - 1ч", day(10, 26)), true)

	// Новый пост определяется по дате, ошибку во времени бот показывает в личке
	tg.take()
	next := channelPost("26.10\nРабота - 8 часов", day(10, 26))
	deliverPost(ctx, b, next, false)
	if latestText(t, b) != next.Text {
		t.Fatal("new post was ignored because of a format error")
	}
	calls := tg.take()
	if text := lastParam(calls, "sendMessage", "text"); !strings.Contains(text, "ожидается формат времени") ||
		!strings.Contains(text, "26.10") || strings.Contains(lastParam(calls, "sendMessage", "reply_markup"), `"callback_data":"`+"s:") {
		t.Fatalf("new post does not show the format error: %+v", calls)
	}
	activeID := liveID(t, b)
	fixed := edit(next, "26.10\nРабота - 8ч", day(10, 27))
	deliverPost(ctx, b, fixed, true)
	if latestText(t, b) != fixed.Text {
		t.Fatalf("fixed new post not accepted, latest = %q", latestText(t, b))
	}
	if calls := tg.take(); !inPlace(calls, activeID, "Неделя 26.10") {
		t.Fatalf("fix did not update the same preview: %+v", calls)
	}

	// Правка старого поста не меняет ни текущую неделю, ни сохранённый текст
	deliverPost(ctx, b, edit(old, "19.10\nРабота - 7ч", day(10, 28)), true)
	if latestText(t, b) != fixed.Text {
		t.Fatal("edit of last week's post became the week post")
	}
	stored, err := b.store.WeekPostByMessage(ctx, -100, int64(old.ID))
	if err != nil || stored.Text != old.Text {
		t.Fatalf("last week's post was changed: %+v %v", stored, err)
	}
	tg.take()
}

func TestOldWeekEditsAreIgnored(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	old := channelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, old, false)
	saveClosedWeek(t, b, old)
	b.clock = func() time.Time { return day(10, 28) }
	deliverPost(ctx, b, channelPost("26.10\nРабота - 8ч", day(10, 26)), false)
	tg.take()
	deliverPost(ctx, b, edit(old, "19.10\nРабота", day(10, 27)), true)
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("the old edit triggered Telegram calls: %+v", calls)
	}
	post, err := b.store.WeekPostByMessage(ctx, old.Chat.ID, int64(old.ID))
	if err != nil || post.Text != old.Text {
		t.Fatalf("the old edit changed stored text: %+v, %v", post, err)
	}
}

func TestBotButtonMovesToNewWeek(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	old := bareChannelPost("23.10\nРабота - 8ч", day(10, 23))
	other := models.InlineKeyboardButton{Text: "Справка", URL: "https://example.com/help"}
	old.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{other}}}
	_, _, err := st.SaveWeekPost(ctx, store.WeekPost{
		UserID: b.userID, ChatID: old.Chat.ID, MessageID: int64(old.ID), Text: old.Text, PostedAt: day(10, 23), Workflow: "legacy",
	})
	if err != nil {
		t.Fatal(err)
	}
	deliverPost(ctx, b, edit(old, old.Text, fixedClock()), true)
	initial := lastParam(tg.take(), "editMessageReplyMarkup", "reply_markup")
	if !strings.Contains(initial, testBotURL) || !strings.Contains(initial, other.URL) {
		t.Fatalf("button was not added beside the existing keyboard: %s", initial)
	}

	b = restartTestBot(t, b)
	b.clock = func() time.Time { return day(10, 26) }
	tg.take()

	next := bareChannelPost("26.10\nРабота - 8ч", day(10, 26))
	deliverPost(ctx, b, next, false)
	var edited []apiCall
	for _, call := range tg.take() {
		if call.method == "editMessageReplyMarkup" {
			edited = append(edited, call)
		}
	}
	if len(edited) != 2 ||
		edited[0].params["message_id"] != fmt.Sprint(next.ID) || !strings.Contains(edited[0].params["reply_markup"], testBotURL) ||
		edited[1].params["message_id"] != fmt.Sprint(old.ID) || strings.Contains(edited[1].params["reply_markup"], testBotURL) ||
		!strings.Contains(edited[1].params["reply_markup"], other.URL) {
		t.Fatalf("button did not move while preserving the old keyboard: %+v", edited)
	}
	deliverPost(ctx, b, edit(old, "23.10\nРабота - 7ч", day(10, 26)), true)
	if calls := tg.take(); countMethod(calls, "editMessageReplyMarkup") != 0 {
		t.Fatalf("editing the old post moved the button back: %+v", calls)
	}
}

func TestDailyReminderCleanupRetriesOnNextWeek(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	b.clock = func() time.Time { return day(11, 20) }
	week := channelPost("16.11\nРабота - 8ч", day(11, 16))
	deliverPost(ctx, b, week, false)
	target := day(b.now().Month(), b.now().Day())
	if err := b.Weeks.DailyReminder(ctx, target); err != nil {
		t.Fatal(err)
	}
	reminders, err := st.DailyReminderMessages(ctx, b.userID, target, target)
	if err != nil || len(reminders) != 1 {
		t.Fatalf("daily reminder was not recorded: %+v, %v", reminders, err)
	}
	reminderID := strconv.Itoa(reminders[0].MessageID)
	tg.take()

	tg.mu.Lock()
	tg.deletesFail, tg.temporaryFailure = true, "editMessageText"
	tg.mu.Unlock()
	deliverPost(ctx, b, edit(week, week.Text+"\n20.11\nРабота - 8ч", target), true)
	if calls := tg.take(); lastParam(calls, "deleteMessage", "message_id") != reminderID {
		t.Fatalf("no attempt to remove reminder: %+v", calls)
	}

	// К понедельнику доступна правка сообщения, даже если Telegram уже не даёт удалить его
	tg.mu.Lock()
	tg.temporaryFailure = ""
	tg.mu.Unlock()
	b.clock = func() time.Time { return day(11, 23) }
	notifier := notify.New(st, weekdays{}, b.Weeks, b.cfg.Location, b.userID, b.cfg.DefaultIssue)
	if err := notifier.Tick(ctx, b.now()); err != nil {
		t.Fatal(err)
	}
	if calls := tg.take(); lastParam(calls, "editMessageText", "message_id") != reminderID ||
		lastParam(calls, "editMessageText", "text") != "Записи за 20.11 добавлены" {
		t.Fatalf("scheduler did not retry reminder cleanup: %+v", calls)
	}
	if reminders, err := st.DailyReminderMessages(ctx, b.userID, target, target); err != nil || len(reminders) != 0 {
		t.Fatalf("resolved reminder is still tracked: %+v, %v", reminders, err)
	}
}
