package bot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/notify"
	"github.com/devWaylander/auto-time-report/internal/store"
)

func TestChannelNotesDoNotReplaceWeekPost(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	monday := day(10, 19)

	week := channelPost("19.10\nРабота - 8ч", monday)
	deliverPost(ctx, b, week, false)
	if latestText(t, b) != week.Text {
		t.Fatal("week post not accepted")
	}

	tg.take()

	// Заметки: ключ отдельной строкой, дата посреди недели, обычный текст
	for _, note := range []string{
		"ABC-123\nспросить у аналитика про лимиты",
		"21.10\nСозвон с командой - 1ч",
		"Купить молоко",
	} {
		deliverPost(ctx, b, channelPost(note, day(10, 21)), false)
	}
	if latestText(t, b) != week.Text {
		t.Fatalf("a note replaced the week post: %q", latestText(t, b))
	}
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("notes produced bot messages: %+v", calls)
	}

	// Правка известного поста принимается, ошибки в ней - сообщением
	deliverPost(ctx, b, edit(week, "19.10\nРабота", day(10, 20)), true)
	if latestText(t, b) != "19.10\nРабота" {
		t.Fatal("edit of the week post was not saved")
	}
	calls := tg.take()
	if texts := tg.sent(calls); len(texts) != 1 || !strings.Contains(texts[0], "ошибки") {
		t.Fatalf("expected one error message, got %q", texts)
	}
	if markup := lastParam(calls, "sendMessage", "reply_markup"); !strings.Contains(markup, "v:status") {
		t.Errorf("error message has no refresh button: %s", markup)
	}
}

// Правка известного поста принимается, даже если первая строка перестала быть датой или ключом задачи
func TestKnownPostEditWithHeading(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	week := channelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, week, false)
	tg.take()

	deliverPost(ctx, b, edit(week, "Неделя 43\n\n19.10\nРабота - 8ч", day(10, 20)), true)
	if latestText(t, b) != "Неделя 43\n\n19.10\nРабота - 8ч" {
		t.Fatal("edit with a heading was ignored")
	}
	if texts := tg.sent(tg.take()); len(texts) != 1 || !strings.Contains(texts[0], "ошибки") {
		t.Fatalf("expected an error notice, got %q", texts)
	}
}

// Новый пост принимается без ошибок, но с пустой датой - об этом сразу уведомление
func TestNewPostWithEmptyDateNotice(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	deliverPost(context.Background(), b, channelPost("19.10\nРабота - 8ч\n\n20.10", day(10, 19)), false)
	if texts := tg.sent(tg.take()); len(texts) != 1 || !strings.Contains(texts[0], "20.10: дата есть") {
		t.Fatalf("expected an empty date notice, got %q", texts)
	}
}

func TestStaleEditDoesNotRollBack(t *testing.T) {
	b, _, _, _ := newTelegramBot(t)
	ctx := context.Background()

	post := channelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, post, false)
	deliverPost(ctx, b, edit(post, "19.10\nРабота - 7ч", day(10, 21)), true)
	deliverPost(ctx, b, edit(post, "19.10\nРабота - 6ч", day(10, 20)), true)
	if got := latestText(t, b); got != "19.10\nРабота - 7ч" {
		t.Fatalf("stale edit rolled the post back to %q", got)
	}
}

func TestTimesheetDeadlineReminder(t *testing.T) {
	ctx := t.Context()
	b, tg, runner, st := newTelegramBot(t)
	monday, tuesday := day(6, 29), day(6, 30)
	b.clock = func() time.Time { return tuesday.Add(14 * time.Hour) }
	due := func() []apiCall {
		t.Helper()
		if err := b.Weeks.DeadlineReminder(ctx, tuesday); err != nil {
			t.Fatal(err)
		}
		return tg.take()
	}
	record := func(d time.Time, issue string, hours int) {
		t.Helper()
		_, err := st.SaveSubmission(ctx, store.Submission{
			UserID: b.userID, IssueKey: issue, WorkDate: d, Duration: time.Duration(hours) * time.Hour, Manual: true,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	post := channelPost("29.06\nРабота - 8ч\n30.06\nРабота - 8ч", monday)
	deliverPost(ctx, b, post, false)
	tg.take()
	record(tuesday, "ABC-1", 7)
	tick := func() error {
		return notify.New(st, weekdays{}, b.Weeks, tz, b.userID, b.cfg.DefaultIssue).Tick(ctx, b.now())
	}
	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	if err := tick(); err == nil {
		t.Fatal("failed deadline delivery was not reported")
	}
	tg.take()
	tg.mu.Lock()
	tg.sendsFail = false
	tg.mu.Unlock()
	if err := tick(); err != nil {
		t.Fatal(err)
	}
	calls := tg.take()
	text := lastParam(calls, "sendMessage", "text")
	const want = `⏰ До 18:00 нужно записать в Jira часы по 30.06 включительно

Отправка на проверку - в пятницу

/submit → «✍️ Записать»`
	if text != want {
		t.Fatalf("deadline message = %q", text)
	}
	b = restartTestBot(t, b)
	tg.take()
	if err := tick(); err != nil || countMethod(tg.take(), "sendMessage") != 0 {
		t.Fatalf("deadline repeated after restart, err=%v", err)
	}
	record(tuesday, "ABC-2", 1)
	if calls = due(); countMethod(calls, "sendMessage") != 1 {
		t.Fatal("missed unrecorded Monday although Tuesday was recorded")
	}
	if _, err := st.AddVacation(ctx, b.userID, monday, monday); err != nil {
		t.Fatal(err)
	}
	if calls = due(); len(calls) != 0 || len(runner.jobs) != 0 {
		t.Fatalf("period already filled: calls=%v, Jira jobs=%v", calls, runner.jobs)
	}
}

func TestMissingWeekPostLinksToConfiguredChannel(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t, withLinkedChannel)
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		info models.ChatFullInfo
		url  string
	}{
		{"public", models.ChatFullInfo{Username: "example_channel"}, "https://t.me/example_channel"},
		{"private invite", models.ChatFullInfo{InviteLink: "https://t.me/+example"}, "https://t.me/+example"},
		{"private pinned", models.ChatFullInfo{PinnedMessage: &models.Message{ID: 123}}, "https://t.me/c/1234567890/123"},
		{"no available link", models.ChatFullInfo{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg.mu.Lock()
			tc.info.ID = b.cfg.ChannelID
			tg.chatInfo = tc.info
			tg.mu.Unlock()
			b.onMessage(ctx, dm("/status"))
			calls := tg.take()
			if text := lastParam(calls, "sendMessage", "text"); text != noWeekPostText {
				t.Fatalf("/status = %q, want %q", text, noWeekPostText)
			}
			if got := lastParam(calls, "getChat", "chat_id"); got != fmt.Sprint(b.cfg.ChannelID) {
				t.Fatalf("getChat for %q, want the configured channel", got)
			}
			markup := lastParam(calls, "sendMessage", "reply_markup")
			if tc.url == "" {
				if strings.Contains(markup, "В канал") {
					t.Fatalf("unexpected channel button: %s", markup)
				}
			} else if !strings.Contains(markup, "В канал") || !strings.Contains(markup, tc.url) {
				t.Fatalf("missing channel link %q: %s", tc.url, markup)
			}
		})
	}
}

// У поста одно живое сообщение: последнее, что бот о нём показал. Правки обновляют его на месте, новая
// проблема приходит новым сообщением внизу, а старое удаляется
func TestLiveMessage(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	week := channelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, week, false)
	tg.take()
	editTo := func(text string) []apiCall {
		deliverPost(ctx, b, edit(week, text, day(10, 20)), true)
		return tg.take()
	}
	press := func(data, messageID string) []apiCall {
		t.Helper()
		id, err := strconv.Atoi(messageID)
		if err != nil {
			t.Fatalf("invalid live message ID %q: %v", messageID, err)
		}
		pressButton(ctx, b, id, data)
		return tg.take()
	}

	// Живого сообщения ещё нет: чистая правка - тишина
	if calls := editTo("19.10\nРабота - 7ч"); len(calls) != 0 {
		t.Fatalf("clean edit without a live message: %+v", calls)
	}
	// /status становится живым, правка обновляет его на месте
	b.onMessage(ctx, dm("/status"))
	tg.take()
	statusID := liveID(t, b)
	if calls := editTo("19.10\nРабота - 3ч"); !inPlace(calls, statusID, "3ч") {
		t.Fatalf("/status was not updated by the edit: %+v", calls)
	}
	// Новая проблема - внизу новое сообщение со статусом и предупреждением, старое удалено
	calls := editTo("19.10\nРабота - 3ч\n\n20.10")
	if !replaced(calls, statusID, "20.10: дата есть") || !strings.Contains(lastParam(calls, "sendRichMessage", "text"), "Неделя") {
		t.Fatalf("new problem did not come as a new message: %+v", calls)
	}
	// Та же проблема при следующей правке - обновление на месте
	warningID := liveID(t, b)
	if calls := editTo("19.10\nРабота - 4ч\n\n20.10"); !inPlace(calls, warningID, "4ч") {
		t.Fatalf("unchanged problem was not updated in place: %+v", calls)
	}
	// Ошибка разбора - снова новое сообщение
	calls = editTo("19.10\nРабота\n\n20.10")
	if !replaced(calls, warningID, "ошибки") {
		t.Fatalf("parse error did not come as a new message: %+v", calls)
	}
	errorID := liveID(t, b)
	if markup := lastParam(calls, "sendMessage", "reply_markup"); markup == "" {
		t.Fatal("error message has no buttons")
	}
	// "Обновить" на нём пересчитывает его на месте, а исправление ставит туда статус
	if calls := press("v:status", errorID); !inPlace(calls, errorID, "ошибки") || liveID(t, b) != errorID {
		t.Fatalf("refresh of the error message: %+v", calls)
	}
	if calls := editTo("19.10\nРабота - 8ч"); !inPlace(calls, errorID, "Неделя") {
		t.Fatalf("fixed post did not show the status in place: %+v", calls)
	}
	// /submit становится живым и остаётся с кнопками записи после правок
	b.onMessage(ctx, dm("/submit"))
	calls = tg.take()
	if !slices.ContainsFunc(calls, func(c apiCall) bool {
		return c.method == "deleteMessage" && c.params["message_id"] == errorID
	}) {
		t.Fatalf("previous live message not deleted: %+v", calls)
	}
	submitID := liveID(t, b)
	calls = editTo("19.10\nРабота - 6ч")
	if !inPlace(calls, submitID, "6ч") || !strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "s:") {
		t.Fatalf("submit preview lost its mode: %+v", calls)
	}
	// Сообщение удалили в чате: бот перестаёт его вести, следующая проблема придёт новым сообщением
	tg.mu.Lock()
	tg.editsFail = true
	tg.mu.Unlock()
	editTo("19.10\nРабота - 5ч")
	if liveID(t, b) != "" {
		t.Fatal("deleted message is still live")
	}
	calls = editTo("19.10\nРабота")
	if countMethod(calls, "deleteMessage") != 0 || countMethod(calls, "sendMessage") != 1 {
		t.Fatalf("problem after the live message was deleted: %+v", calls)
	}
	tg.mu.Lock()
	tg.editsFail = false
	tg.mu.Unlock()
	// "Скрыть" убирает сообщение, и бот его больше не трогает
	b.onMessage(ctx, dm("/submit"))
	tg.take()
	hidden := liveID(t, b)
	tg.mu.Lock()
	tg.deletesFail = true
	tg.mu.Unlock()
	calls = press("x", hidden)
	if lastParam(calls, "editMessageText", "message_id") != hidden ||
		lastParam(calls, "editMessageText", "text") != "Сообщение скрыто" ||
		lastParam(calls, "editMessageText", "reply_markup") != `{"inline_keyboard":[]}` {
		t.Fatalf("non-deletable message was not hidden: %+v", calls)
	}
	if calls := editTo("19.10\nРабота - 8ч"); len(calls) != 0 {
		t.Fatalf("hidden message was touched: %+v", calls)
	}
}

// /status -> "К отправке" перерисовывает то же сообщение с кнопками записи, "Статус" присылает новое
func TestPreviewButtons(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч", day(10, 19)), false)
	tg.take()

	status := dm("/status")
	b.onMessage(ctx, status)
	calls := tg.take()
	if countMethod(calls, "sendRichMessage") != 1 || !strings.Contains(lastParam(calls, "sendRichMessage", "reply_markup"), "v:submit") {
		t.Fatalf("/status has no way to submit: %+v", calls)
	}
	if calls[0].method != "sendRichMessage" || lastParam(calls, "deleteMessage", "message_id") != fmt.Sprint(status.ID) {
		t.Fatalf("/status was not deleted after the preview was sent: %+v", calls)
	}

	statusID := activeView(t, b).MessageID
	press := func(data string, messageID int) []apiCall {
		pressButton(ctx, b, messageID, data)
		return tg.take()
	}

	calls = press("v:submit", statusID)
	if countMethod(calls, "sendMessage") != 0 || countMethod(calls, "sendRichMessage") != 0 || lastParam(calls, "editMessageText", "message_id") != fmt.Sprint(statusID) ||
		!strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "s:") {
		t.Fatalf("submit view did not replace the message: %+v", calls)
	}

	if err := b.Weeks.WeeklyPreview(ctx); err != nil {
		t.Fatal(err)
	}
	calls = tg.take()
	fridayID := activeView(t, b).MessageID
	if lastParam(calls, "deleteMessage", "message_id") != fmt.Sprint(statusID) || fridayID == statusID {
		t.Fatalf("weekly preview did not replace the previous status: %+v", calls)
	}
	if calls := press("v:status", statusID); len(calls) != 1 ||
		lastParam(calls, "answerCallbackQuery", "text") != "Предпросмотр устарел" || activeView(t, b).MessageID != fridayID {
		t.Fatalf("stale refresh touched the weekly preview: %+v", calls)
	}
	if calls := press("v:submit", fridayID); !inPlace(calls, fmt.Sprint(fridayID), "Конец рабочей недели") ||
		!strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "s:") {
		t.Fatalf("weekly preview lost its header or buttons on refresh: %+v", calls)
	}

	calls = press("v:new", fridayID)
	if countMethod(calls, "editMessageText") != 0 || countMethod(calls, "sendRichMessage") != 1 {
		t.Fatalf("status button did not send a new preview: %+v", calls)
	}

	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	b.onMessage(ctx, dm("/submit"))
	if calls := tg.take(); countMethod(calls, "sendRichMessage") != 1 || countMethod(calls, "deleteMessage") != 0 {
		t.Fatalf("the command was not kept after a failed send: %+v", calls)
	}
}

func TestSubmitPreviewPreservesBlankLines(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := t.Context()
	monday := day(11, 30)
	b.clock = func() time.Time { return monday.Add(12 * time.Hour) }
	deliverPost(ctx, b, channelPost("30.11\nРабота - 8ч", monday), false)
	post, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSubmission(ctx, store.Submission{
		UserID: b.userID, WeekPostID: post.ID, WorkDate: monday, IssueKey: "ABC-1",
		Duration: 8 * time.Hour, WorklogID: 1, PeriodID: 228,
	}); err != nil {
		t.Fatal(err)
	}
	tg.take()
	b.onMessage(ctx, dm("/submit"))
	sent := tg.take()
	refresh := buttonCallback(t, lastParam(sent, "sendRichMessage", "reply_markup"), "🔄 Обновить")
	pressButton(ctx, b, activeView(t, b).MessageID, refresh)

	const want = "<b>Итого: 8ч</b> из 40ч по норме (не хватает 32ч)<br>&#8288;<br>" +
		"✅ В Jira есть всё из поста<br>&#8288;<br>На проверку после заполнения всех рабочих дней"
	for _, html := range []string{lastParam(sent, "sendRichMessage", "text"), lastParam(tg.take(), "editMessageText", "text")} {
		if !strings.Contains(html, want) {
			t.Errorf("submit preview lost blank lines:\n%s", html)
		}
	}
}

func TestLivePreviewAdaptsToLongestDuration(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	week := channelPost("19.10\nРабота - 8ч\n20.10\nРабота - 7ч", day(10, 19))
	deliverPost(ctx, b, week, false)
	tg.take()
	b.onMessage(ctx, dm("/status"))
	short := lastParam(tg.take(), "sendRichMessage", "text")
	active := liveID(t, b)
	if !strings.Contains(short, "Итого: 15ч") {
		t.Fatalf("initial preview: %s", short)
	}

	deliverPost(ctx, b, edit(week, week.Text+"\nABC-2\n20.10\nСозвон - 30м", day(10, 23)), true)
	calls := tg.take()
	if !inPlace(calls, active, "Итого: 15ч 30м") || liveID(t, b) != active {
		t.Fatalf("longer duration did not update the active preview: %+v", calls)
	}
	if text := lastParam(calls, "editMessageText", "text"); !strings.Contains(text, "ABC-1 7ч, ABC-2 30м") {
		t.Fatalf("edited tasks missing from preview: %s", text)
	}

	deliverPost(ctx, b, edit(week, week.Text, day(10, 23).Add(time.Minute)), true)
	calls = tg.take()
	if !inPlace(calls, active, "Итого: 15ч") || liveID(t, b) != active || lastParam(calls, "editMessageText", "text") != short {
		t.Fatalf("preview did not shrink once the longer value was removed: %+v", calls)
	}
}

func TestMiniAppPreview(t *testing.T) {
	b, tg, _, st := newTelegramBot(t, func(c *Config) { c.MiniAppURL = &url.URL{Scheme: "https", Host: "example.com", Path: "/preview"} })
	ctx := context.Background()
	week := channelPost("19.10\nРабота - 8ч\n20.10\nРабота - 7ч 30м", day(10, 19))
	deliverPost(ctx, b, week, false)
	tg.take()
	b.onMessage(ctx, dm("/status"))
	calls := tg.take()
	text := lastParam(calls, "sendRichMessage", "text")
	if !strings.Contains(text, "<details><summary>Отобразить старый формат</summary><blockquote><table compact>") ||
		!strings.Contains(text, "</blockquote></details>") || !strings.Contains(text, "Итого: 15ч 30м") {
		t.Fatalf("collapsed preview = %s", text)
	}
	post, err := st.WeekPostByMessage(ctx, week.Chat.ID, int64(week.ID))
	if err != nil {
		t.Fatal(err)
	}
	link := fmt.Sprintf("https://example.com/preview?post=%d", post.ID)
	markup := lastParam(calls, "sendRichMessage", "reply_markup")
	if !strings.Contains(markup, `"web_app":{"url":"`+link+`"}`) || !strings.Contains(markup, "v:submit") || !strings.Contains(markup, "v:status") {
		t.Fatalf("preview keyboard = %s", markup)
	}

	request := func(method, target, data string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		b.MiniApp.ServeHTTP(response, httptest.NewRequest(method, target, strings.NewReader(data)))
		return response
	}
	page := request(http.MethodGet, link, "")
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), "Итого:") || page.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("public page response = %d, %s", page.Code, page.Body)
	}
	signed := signedMiniAppData(b.cfg.Token.Reveal(), b.cfg.OwnerID, b.now())
	for _, tt := range []struct {
		name, link, data string
		code             int
	}{
		{"missing signature", link, "", http.StatusUnauthorized},
		{"changed signature", link, signed + "x", http.StatusUnauthorized},
		{"different user", link, signedMiniAppData(b.cfg.Token.Reveal(), 7, b.now()), http.StatusUnauthorized},
		{"expired", link, signedMiniAppData(b.cfg.Token.Reveal(), b.cfg.OwnerID, b.now().Add(-16*time.Minute)), http.StatusUnauthorized},
		{"stale post", "https://example.com/preview?post=999999", signed, http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := request(http.MethodPost, tt.link, tt.data)
			if got.Code != tt.code || strings.Contains(got.Body.String(), "Итого:") {
				t.Fatalf("response = %d, %s", got.Code, got.Body)
			}
		})
	}
	card := request(http.MethodPost, link, signed)
	if card.Code != http.StatusOK || !strings.Contains(card.Body.String(), "<td>8ч</td>") ||
		!strings.Contains(card.Body.String(), "<td>7ч 30м</td>") || !strings.Contains(card.Body.String(), "Итого: 15ч 30м") {
		t.Fatalf("preview response = %d, %s", card.Code, card.Body)
	}
	archived := "<b>Сохранённый итог</b>\n<pre>Пн 19.10  8ч  ☑️</pre>\n<b>Итого: 8ч</b>"
	if err := st.SaveWeekArchive(ctx, post.ID, archived); err != nil {
		t.Fatal(err)
	}
	b.onMessage(ctx, dm(fmt.Sprintf("/start week_%d", post.ID)))
	calls = tg.take()
	if got := lastParam(calls, "sendRichMessage", "reply_markup"); !strings.Contains(got, fmt.Sprintf("archive=1\\u0026post=%d", post.ID)) {
		t.Fatalf("archive keyboard = %s", got)
	}
	card = request(http.MethodPost, link+"&archive=1", signed)
	if card.Code != http.StatusOK || !strings.Contains(card.Body.String(), "Сохранённый итог") || !strings.Contains(card.Body.String(), "<td>8ч</td>") {
		t.Fatalf("archive response = %d, %s", card.Code, card.Body)
	}
}

func TestDailyReminderRemovedWhenDateIsFilled(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	b.clock = func() time.Time { return day(11, 18) }
	week := channelPost("16.11\nРабота - 8ч", day(11, 16))
	deliverPost(ctx, b, week, false)
	tg.take()

	target := day(b.now().Month(), b.now().Day())
	notifier := notify.New(st, weekdays{}, b.Weeks, b.cfg.Location, b.userID, b.cfg.DefaultIssue)
	if err := notifier.Tick(ctx, target.Add(20*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if calls := tg.take(); !strings.Contains(lastParam(calls, "sendMessage", "text"), "ср 18.11") {
		t.Fatalf("daily reminder was not sent: %+v", calls)
	}
	reminders, err := st.DailyReminderMessages(ctx, b.userID, target, target)
	if err != nil || len(reminders) != 1 {
		t.Fatalf("daily reminder was not recorded: %+v, %v", reminders, err)
	}
	reminderID := strconv.Itoa(reminders[0].MessageID)
	b.onMessage(ctx, dm("/status"))
	active := liveID(t, b)
	tg.take()

	b = restartTestBot(t, b)
	b.clock = func() time.Time { return day(11, 19) }
	tg.take()
	otherDay := week.Text + "\n17.11\nРабота - 8ч"
	deliverPost(ctx, b, edit(week, otherDay, day(11, 19)), true)
	if calls := tg.take(); countMethod(calls, "deleteMessage") != 0 || !inPlace(calls, active, "Итого: 16ч") {
		t.Fatalf("editing another day changed the reminder: %+v", calls)
	}
	corrected := otherDay + "\n18.11\nРабота - 8ч"
	deliverPost(ctx, b, edit(week, corrected, day(11, 19).Add(time.Minute)), true)
	if calls := tg.take(); lastParam(calls, "deleteMessage", "message_id") != reminderID ||
		countMethod(calls, "deleteMessage") != 1 || lastParam(calls, "editMessageText", "message_id") != active ||
		!strings.Contains(lastParam(calls, "editMessageText", "text"), "Итого: 24ч") {
		t.Fatalf("fix did not remove the reminder and update the preview: %+v", calls)
	}
	if reminders, err := st.DailyReminderMessages(ctx, b.userID, target, target); err != nil || len(reminders) != 0 {
		t.Fatalf("removed reminder is still tracked: %+v, %v", reminders, err)
	}
	if claimed, err := st.ClaimNotification(ctx, b.userID, store.NotificationDaily, target); err != nil || claimed {
		t.Fatalf("reminder could be sent again: %v, %v", claimed, err)
	}
}

// Под постом недели бот вешает кнопку возврата в бота - один раз, только под постом недели. Telegram не дал -
// больше не пытается
func TestBotButtonUnderWeekPost(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()

	deliverPost(ctx, b, bareChannelPost("Купить молоко", day(10, 19)), false)
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("note got a button: %+v", calls)
	}
	week := bareChannelPost("19.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, week, false)
	calls := tg.take()
	if countMethod(calls, "editMessageReplyMarkup") != 1 || lastParam(calls, "editMessageReplyMarkup", "message_id") != fmt.Sprint(week.ID) ||
		!strings.Contains(lastParam(calls, "editMessageReplyMarkup", "reply_markup"), testBotURL) {
		t.Fatalf("week post got no button: %+v", calls)
	}
	// Правка уже с кнопкой - повторно не вешаем
	withButton := edit(week, "19.10\nРабота - 7ч", day(10, 20))
	withButton.ReplyMarkup = channelPost("", day(10, 20)).ReplyMarkup
	deliverPost(ctx, b, withButton, true)
	if calls := tg.take(); countMethod(calls, "editMessageReplyMarkup") != 0 {
		t.Fatalf("button attached again: %+v", calls)
	}
	// Telegram не дал повесить кнопку - бот больше не пытается
	tg.mu.Lock()
	tg.markupFails = true
	tg.mu.Unlock()
	deliverPost(ctx, b, edit(week, "19.10\nРабота - 6ч", day(10, 21)), true)
	tg.take()
	deliverPost(ctx, b, edit(week, "19.10\nРабота - 5ч", day(10, 22)), true)
	if calls := tg.take(); countMethod(calls, "editMessageReplyMarkup") != 0 {
		t.Fatalf("bot keeps trying after a refusal: %+v", calls)
	}
}

func TestWeekArchiveButtonLifecycle(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t, withLinkedChannel)
	ctx := context.Background()
	runner.inJira = map[string]time.Duration{"2026-10-19": 8 * time.Hour}
	text := "19.10\nРевью кода - 8ч\n20.10\nРабота - 8ч\n21.10\nРабота - 8ч\n22.10\nРабота - 8ч\n23.10\nРабота - 8ч"
	old := bareChannelPost(text, day(10, 19))
	old.Chat.ID = b.cfg.ChannelID
	other := models.InlineKeyboardButton{Text: "Справка", URL: "https://example.com/help"}
	old.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{other}}}
	deliverPost(ctx, b, old, false)
	tg.take()
	post, err := st.WeekPostByMessage(ctx, old.Chat.ID, int64(old.ID))
	if err != nil {
		t.Fatal(err)
	}

	submit := func(approval bool) []apiCall {
		b.onMessage(ctx, dm("/submit"))
		tg.take()
		b.pending = &pendingSubmit{
			postID: post.ID, hash: hashText(text), approve: approval,
			promptID: 7, expires: b.clock().Add(time.Minute),
		}
		b.onMessage(ctx, replyDM("test-passphrase", 7))
		return tg.take()
	}
	if calls := submit(false); countMethod(calls, "editMessageReplyMarkup") != 0 ||
		!strings.Contains(lastParam(calls, "editMessageText", "text"), "можно отправить на проверку") {
		t.Fatalf("recording worklogs prematurely archived the week: %+v", calls)
	}

	payload := "week_" + strconv.FormatInt(post.ID, 10)
	archiveLink := testBotURL + "?start=" + payload
	calls := submit(true)
	markup := lastParam(calls, "editMessageReplyMarkup", "reply_markup")
	if lastParam(calls, "editMessageReplyMarkup", "message_id") != fmt.Sprint(old.ID) ||
		!strings.Contains(markup, archiveButtonText) || !strings.Contains(markup, archiveLink) ||
		!strings.Contains(markup, other.URL) || strings.Contains(markup, "🤖 В бота") {
		t.Fatalf("approval did not replace only the bot button: %+v", calls)
	}

	// Архив открывается даже во время ожидания фразы и не меняет живой предпросмотр
	active := liveID(t, b)
	pending := &pendingSubmit{expires: b.clock().Add(time.Minute)}
	b.pending = pending
	b.onMessage(ctx, dm("/start "+payload))
	calls = tg.take()
	if result := lastParam(calls, "sendRichMessage", "text"); !strings.Contains(result, "Всё записано и отправлено на проверку") || !strings.Contains(result, "вручную") ||
		strings.Contains(result, "сегодня") || b.pending != pending || liveID(t, b) != active {
		t.Fatalf("incorrect archived result or changed bot state: %+v", calls)
	}
	if markup := lastParam(calls, "sendRichMessage", "reply_markup"); !strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", old.ID)) ||
		!strings.Contains(markup, "Скрыть") || strings.Contains(markup, "Обновить") {
		t.Fatalf("archive has incorrect controls: %s", markup)
	}
	b.pending = nil

	changed := edit(old, strings.Replace(text, "23.10\nРабота - 8ч", "23.10\nРабота - 7ч", 1), day(10, 23))
	changed.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{other}, {{Text: archiveButtonText, URL: archiveLink}},
	}}
	deliverPost(ctx, b, changed, true)
	calls = tg.take()
	if markup := lastParam(calls, "editMessageReplyMarkup", "reply_markup"); !strings.Contains(markup, "🤖 В бота") ||
		!strings.Contains(markup, other.URL) || strings.Contains(markup, archiveLink) {
		t.Fatalf("mismatch did not restore the working button: %+v", calls)
	}
	b.onMessage(ctx, dm("/start "+payload))
	if calls := tg.take(); lastParam(calls, "sendMessage", "text") != "Итог недели недоступен" {
		t.Fatalf("the old archive is available after a mismatch: %+v", calls)
	}

	restored := edit(old, text, day(10, 23).Add(time.Hour))
	restored.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{other}, {{Text: "🤖 В бота", URL: testBotURL}},
	}}
	deliverPost(ctx, b, restored, true)
	if calls := tg.take(); !strings.Contains(lastParam(calls, "editMessageReplyMarkup", "reply_markup"), archiveLink) {
		t.Fatalf("matching worklogs did not restore the archive: %+v", calls)
	}

	b.clock = func() time.Time { return day(10, 26) }
	next := bareChannelPost("26.10", day(10, 26))
	next.Chat.ID = old.Chat.ID
	deliverPost(ctx, b, next, false)
	calls = tg.take()
	if countMethod(calls, "editMessageReplyMarkup") != 1 ||
		lastParam(calls, "editMessageReplyMarkup", "message_id") != fmt.Sprint(next.ID) {
		t.Fatalf("starting the new week changed the archived button: %+v", calls)
	}
	deliverPost(ctx, b, edit(old, "19.10\nРабота", day(10, 26)), true)
	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("the archived post edit triggered Telegram calls: %+v", calls)
	}
	b.onMessage(ctx, dm("/start "+payload))
	if result := lastParam(tg.take(), "sendRichMessage", "text"); !strings.Contains(result, "Неделя 19.10") ||
		!strings.Contains(result, "Всё записано и отправлено на проверку") {
		t.Fatalf("the archived week was lost after rollover: %q", result)
	}
}

func TestWeekArchiveReplacesPreviousCard(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	saveArchive := func(messageID int64, archiveText string) string {
		t.Helper()
		post, _, err := st.SaveWeekPost(ctx, store.WeekPost{
			UserID: b.userID, ChatID: b.cfg.ChannelID, MessageID: messageID, PostedAt: day(10, 12),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SaveWeekArchive(ctx, post.ID, archiveText); err != nil {
			t.Fatal(err)
		}
		return "week_" + strconv.FormatInt(post.ID, 10)
	}
	const savedText = "Итог первой недели"
	first, other := saveArchive(42, savedText), saveArchive(43, "Итог второй недели")
	b.onMessage(ctx, dm("/status"))
	active := liveID(t, b)
	tg.take()

	b.onMessage(ctx, dm("/start "+first))
	tg.take()
	post, err := st.WeekPostByMessage(ctx, b.cfg.ChannelID, 42)
	if err != nil {
		t.Fatal(err)
	}
	old, err := st.WeekArchive(ctx, b.userID, b.cfg.ChannelID, post.ID)
	if err != nil || old.MessageID == 0 || old.Text != savedText {
		t.Fatalf("archive card was not saved: %+v, %v", old, err)
	}
	b.onMessage(ctx, dm("/start "+other))
	if calls := tg.take(); countMethod(calls, "deleteMessage") != 1 || lastParam(calls, "sendMessage", "text") != "Итог второй недели" {
		t.Fatalf("opening another archive changed the formatting or touched the previous card: %+v", calls)
	}

	b = restartTestBot(t, b)
	tg.take()
	b.onMessage(ctx, dm("/start "+first))
	calls := tg.take()
	if countMethod(calls, "sendMessage") != 1 || countMethod(calls, "deleteMessage") != 2 || liveID(t, b) != active ||
		!slices.ContainsFunc(calls, func(c apiCall) bool {
			return c.method == "deleteMessage" && c.params["message_id"] == fmt.Sprint(old.MessageID)
		}) {
		t.Fatalf("opening the same archive did not replace its card: %+v", calls)
	}

	current, err := st.WeekArchive(ctx, b.userID, b.cfg.ChannelID, post.ID)
	if err != nil || current.MessageID == old.MessageID {
		t.Fatalf("replacement card was not saved: %+v, %v", current, err)
	}
	tg.mu.Lock()
	tg.deletesFail = true
	tg.mu.Unlock()
	b.onMessage(ctx, dm("/start "+first))
	calls = tg.take()
	if lastParam(calls, "editMessageText", "message_id") != fmt.Sprint(current.MessageID) ||
		lastParam(calls, "editMessageText", "text") != "Итог недели обновлён" ||
		lastParam(calls, "editMessageText", "reply_markup") != `{"inline_keyboard":[]}` {
		t.Fatalf("the previous archive was not compacted after failed deletion: %+v", calls)
	}
}

func signedMiniAppData(token string, id int64, at time.Time) string {
	user := fmt.Sprintf(`{"id":%d,"first_name":"Mini App"}`, id)
	authDate := strconv.FormatInt(at.Unix(), 10)
	check := "auth_date=" + authDate + "\nquery_id=query\nsignature=signature\nuser=" + user
	secret := hmac.New(sha256.New, []byte("WebAppData"))
	_, _ = secret.Write([]byte(token))
	mac := hmac.New(sha256.New, secret.Sum(nil))
	_, _ = mac.Write([]byte(check))
	return url.Values{
		"auth_date": {authDate}, "query_id": {"query"}, "signature": {"signature"}, "user": {user},
		"hash": {fmt.Sprintf("%x", mac.Sum(nil))},
	}.Encode()
}
