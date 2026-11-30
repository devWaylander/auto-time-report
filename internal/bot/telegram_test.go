package bot

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/notify"
	"github.com/devWaylander/auto-time-report/internal/secret"
	"github.com/devWaylander/auto-time-report/internal/store"
	"github.com/devWaylander/auto-time-report/internal/store/storetest"
)

// apiCall - один запрос бота к Bot API
type apiCall struct {
	method string
	params map[string]string
}

func (c apiCall) text() string {
	if raw := c.params["rich_message"]; raw != "" {
		var rich models.InputRichMessage
		if err := json.Unmarshal([]byte(raw), &rich); err == nil {
			return rich.HTML
		}
	}
	return c.params["text"]
}

func isMessageSend(method string) bool {
	return method == "sendMessage" || method == "sendRichMessage"
}

// fakeTelegram записывает вызовы Bot API и отвечает успехом
type fakeTelegram struct {
	mu       sync.Mutex
	calls    []apiCall
	nextID   int
	chatInfo models.ChatFullInfo
	// Правка сообщения не проходит: его будто удалили в чате
	editsFail        bool
	temporaryFailure string // метод Telegram, отвечающий 500
	// Telegram больше не даёт удалить старое сообщение
	deletesFail bool
	// Telegram не принимает новое сообщение
	sendsFail bool
	// Кнопку под постом канала повесить нельзя: у бота нет права редактировать сообщения
	markupFails bool
	// Telegram отклоняет отправку HTML-виджета
	widgetDenied bool
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	params := map[string]string{}
	_ = r.ParseMultipartForm(1 << 20)
	for k, v := range r.PostForm {
		params[k] = v[0]
	}

	f.mu.Lock()
	f.calls = append(f.calls, apiCall{method: method, params: params})
	f.nextID++
	id := f.nextID
	chatInfo := f.chatInfo
	editsFail, deletesFail, sendsFail, markupFails := f.editsFail, f.deletesFail, f.sendsFail, f.markupFails
	temporaryFailure := f.temporaryFailure
	widgetDenied := f.widgetDenied
	f.mu.Unlock()

	if method == temporaryFailure {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 500, "description": "Internal Server Error"})
		return
	}
	if markupFails && method == "editMessageReplyMarkup" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message can't be edited"})
		return
	}

	if editsFail && method == "editMessageText" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message to edit not found"})
		return
	}
	if deletesFail && method == "deleteMessage" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: message can't be deleted"})
		return
	}
	if sendsFail && isMessageSend(method) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 500, "description": "Internal Server Error"})
		return
	}
	if widgetDenied && method == "sendWidget" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: INPUT_MEDIA_WIDGET_NOT_ALLOWED"})
		return
	}

	var result any = true
	switch method {
	case "getMe":
		result = map[string]any{"id": 1, "is_bot": true, "first_name": "bot", "username": "bot"}
	case "getChat":
		result = chatInfo
	case "sendMessage", "sendRichMessage", "sendWidget", "editMessageText", "editMessageReplyMarkup":
		result = map[string]any{"message_id": 1000 + id, "date": 0, "chat": map[string]any{"id": 42, "type": "private"}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}

func (f *fakeTelegram) take() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

func (f *fakeTelegram) sent(calls []apiCall) []string {
	var texts []string
	for _, c := range calls {
		if isMessageSend(c.method) || c.method == "editMessageText" {
			texts = append(texts, c.text())
		}
	}
	return texts
}

func countMethod(calls []apiCall, method string) int {
	n := 0
	for _, c := range calls {
		if c.method == method {
			n++
		}
	}
	return n
}

// fakeRunner вместо корпоративной части: запоминает фразу и задание, "записывает" всё,
// кроме дней из inJira - те будто уже стоят в Jira руками
type fakeRunner struct {
	passphrase string
	jobs       []corp.Job
	inJira     map[string]time.Duration // дата 2006-01-02 -> сколько стоит в Jira
}

func (r *fakeRunner) Run(_ context.Context, passphrase []byte, job corp.Job, hooks corp.Hooks) (corp.Outcome, error) {
	r.passphrase = string(passphrase)
	r.jobs = append(r.jobs, job)
	out := corp.Outcome{}
	for i, w := range job.Worklogs {
		if d, ok := r.inJira[w.Date.Format("2006-01-02")]; ok {
			res := corp.WorklogResult{Job: w, Status: corp.StatusAlreadyInJira, InJira: d}
			hooks.Found(res)
			out.Worklogs = append(out.Worklogs, res)
			continue
		}
		res := corp.WorklogResult{Job: w, Status: corp.StatusCreated, WorklogID: int64(5000 + i), PeriodID: 228}
		if err := hooks.Created(res); err != nil {
			return out, err
		}
		out.Worklogs = append(out.Worklogs, res)
	}
	if job.RequestApproval {
		out.Approved = slices.Clone(job.KnownPeriods)
		for _, worklog := range out.Worklogs {
			if worklog.Status == corp.StatusCreated && !slices.Contains(out.Approved, worklog.PeriodID) {
				out.Approved = append(out.Approved, worklog.PeriodID)
			}
		}
	}
	return out, nil
}

func testBotConfig(t *testing.T) (Config, *store.Store, int64) {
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
	return Config{Token: "123:secret-token", OwnerID: 42, ChannelID: -100, DefaultIssue: "ABC-1", Location: tz}, st, u.ID
}

func newTelegramBot(t *testing.T, options ...func(*Config)) (*Bot, *fakeTelegram, *fakeRunner, *store.Store) {
	t.Helper()
	tg := &fakeTelegram{}
	srv := httptest.NewServer(tg)
	t.Cleanup(srv.Close)

	cfg, st, userID := testBotConfig(t)
	runner := &fakeRunner{}
	cfg.ServerURL = srv.URL
	for _, opt := range options {
		opt(&cfg)
	}
	b, err := New(cfg, st, weekdays{}, runner, userID)
	if err != nil {
		t.Fatal(err)
	}
	b.clock = fixedClock
	tg.take()
	return b, tg, runner, st
}

var nextMessageID = 100

func withLinkedChannel(c *Config) { c.ChannelID = -1001234567890 }

const testBotURL = "https://t.me/bot"

// channelPost - сообщение канала. Кнопка возврата в бота под ним уже есть, как у поста недели после первой
// правки: тесты про неё используют bareChannelPost
func channelPost(text string, posted time.Time) *models.Message {
	m := bareChannelPost(text, posted)
	m.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: "🤖 В бота", URL: testBotURL}}}}
	return m
}

func bareChannelPost(text string, posted time.Time) *models.Message {
	nextMessageID++
	return &models.Message{ID: nextMessageID, Date: int(posted.Unix()), Chat: models.Chat{ID: -100}, Text: text}
}

func edit(msg *models.Message, text string, at time.Time) *models.Message {
	e := *msg
	e.Text, e.EditDate = text, int(at.Unix())
	return &e
}

func dm(text string) *models.Message {
	nextMessageID++
	return &models.Message{ID: nextMessageID, From: &models.User{ID: 42}, Chat: models.Chat{ID: 42}, Text: text}
}

func replyDM(text string, promptID int) *models.Message {
	msg := dm(text)
	msg.ReplyToMessage = &models.Message{ID: promptID}
	return msg
}

func latestText(t *testing.T, b *Bot) string {
	t.Helper()
	p, err := b.store.LatestWeekPost(context.Background(), b.userID)
	if err != nil {
		t.Fatal(err)
	}
	return p.Text
}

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

// liveID - активное сообщение, пусто если его нет
func liveID(t *testing.T, b *Bot) string {
	id := activeView(t, b).MessageID
	if id == 0 {
		return ""
	}
	return strconv.Itoa(id)
}

// inPlace - сообщение messageID обновлено на месте: ни новых, ни удалённых сообщений
func inPlace(calls []apiCall, messageID, want string) bool {
	return countMethod(calls, "sendMessage") == 0 && countMethod(calls, "sendRichMessage") == 0 && countMethod(calls, "deleteMessage") == 0 &&
		lastParam(calls, "editMessageText", "message_id") == messageID &&
		strings.Contains(lastParam(calls, "editMessageText", "text"), want)
}

// replaced - старое живое сообщение удалено, внизу новое с want
func replaced(calls []apiCall, old, want string) bool {
	return lastParam(calls, "deleteMessage", "message_id") == old && countMethod(calls, "sendMessage")+countMethod(calls, "sendRichMessage") == 1 &&
		strings.Contains(lastParam(calls, "sendMessage", "text")+lastParam(calls, "sendRichMessage", "text"), want)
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
		id, _ := strconv.Atoi(messageID)
		b.onCallback(ctx, &models.CallbackQuery{
			ID: "cb", From: models.User{ID: b.cfg.OwnerID}, Data: data,
			Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: id}},
		})
		return tg.take()
	}

	// Живого сообщения ещё нет: чистая правка - тишина
	if calls := editTo("19.10\nРабота - 7ч"); len(calls) != 0 {
		t.Fatalf("clean edit without a live message: %+v", calls)
	}
	// /status становится живым, правка обновляет его на месте
	b.onMessage(ctx, dm("/status"))
	tg.take()
	a := liveID(t, b)
	if calls := editTo("19.10\nРабота - 3ч"); !inPlace(calls, a, "3ч") {
		t.Fatalf("/status was not updated by the edit: %+v", calls)
	}
	// Новая проблема - внизу новое сообщение со статусом и предупреждением, старое удалено
	calls := editTo("19.10\nРабота - 3ч\n\n20.10")
	if !replaced(calls, a, "20.10: дата есть") || !strings.Contains(lastParam(calls, "sendRichMessage", "text"), "Неделя") {
		t.Fatalf("new problem did not come as a new message: %+v", calls)
	}
	// Та же проблема при следующей правке - обновление на месте
	c := liveID(t, b)
	if calls := editTo("19.10\nРабота - 4ч\n\n20.10"); !inPlace(calls, c, "4ч") {
		t.Fatalf("unchanged problem was not updated in place: %+v", calls)
	}
	// Ошибка разбора - снова новое сообщение
	calls = editTo("19.10\nРабота\n\n20.10")
	if !replaced(calls, c, "ошибки") {
		t.Fatalf("parse error did not come as a new message: %+v", calls)
	}
	e := liveID(t, b)
	if markup := lastParam(calls, "sendMessage", "reply_markup"); markup == "" {
		t.Fatal("error message has no buttons")
	}
	// "Обновить" на нём пересчитывает его на месте, а исправление ставит туда статус
	if calls := press("v:status", e); !inPlace(calls, e, "ошибки") || liveID(t, b) != e {
		t.Fatalf("refresh of the error message: %+v", calls)
	}
	if calls := editTo("19.10\nРабота - 8ч"); !inPlace(calls, e, "Неделя") {
		t.Fatalf("fixed post did not show the status in place: %+v", calls)
	}
	// /submit становится живым и остаётся с кнопками записи после правок
	b.onMessage(ctx, dm("/submit"))
	calls = tg.take()
	if !slices.ContainsFunc(calls, func(c apiCall) bool {
		return c.method == "deleteMessage" && c.params["message_id"] == e
	}) {
		t.Fatalf("previous live message not deleted: %+v", calls)
	}
	s := liveID(t, b)
	calls = editTo("19.10\nРабота - 6ч")
	if !inPlace(calls, s, "6ч") || !strings.Contains(lastParam(calls, "editMessageText", "reply_markup"), "s:") {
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

func saveClosedWeek(t *testing.T, b *Bot, msg *models.Message) {
	t.Helper()
	ctx := context.Background()
	post, err := b.store.WeekPostByMessage(ctx, msg.Chat.ID, int64(msg.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := b.store.SaveWeekArchive(ctx, post.ID, "Сохранённый итог"); err != nil {
		t.Fatal(err)
	}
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

func TestDailyReminderRemovedWhenDateIsFilled(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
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

	b, err = New(b.cfg, st, weekdays{}, runner, b.userID)
	if err != nil {
		t.Fatal(err)
	}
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

func TestMissingCurrentWeekPost(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t, withLinkedChannel)
	ctx := context.Background()
	old := channelPost("23.10\nРабота - 8ч", day(10, 23))
	old.Chat.ID = b.cfg.ChannelID
	deliverPost(ctx, b, old, false)
	saveClosedWeek(t, b, old)
	tg.take()
	// Ссылка на последний принятый пост доступна и после перезапуска
	restarted, err := New(b.cfg, st, weekdays{}, runner, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b = restarted
	b.clock = func() time.Time { return day(10, 26) }
	tg.take()
	tg.mu.Lock()
	tg.deletesFail = true
	tg.mu.Unlock()
	if err := b.Weeks.DailyReminder(ctx, day(b.now().Month(), b.now().Day())); err != nil {
		t.Fatal(err)
	}
	calls := tg.take()
	if text := lastParam(calls, "sendMessage", "text"); text != "📝 "+noWeekPostText {
		t.Fatalf("reminder = %q, want a missing current week post", text)
	}
	if markup := lastParam(calls, "sendMessage", "reply_markup"); !strings.Contains(markup, "В канал") ||
		!strings.Contains(markup, fmt.Sprintf("https://t.me/c/1234567890/%d", old.ID)) || countMethod(calls, "getChat") != 0 {
		t.Fatalf("reminder does not link to the last known post: %+v", calls)
	}
	waitingID := liveID(t, b)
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

func TestPassphraseStartingWithSlash(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()

	post := channelPost("19.10\nРабота - 8ч\n\n20.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, post, false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}

	msg := replyDM("/Str0ng-Passphrase-XYZ", 7)
	b.onMessage(ctx, msg)

	if runner.passphrase != "/Str0ng-Passphrase-XYZ" {
		t.Fatalf("runner got passphrase %q", runner.passphrase)
	}
	calls := tg.take()
	deleted := map[string]bool{}
	for _, c := range calls {
		if c.method == "deleteMessage" {
			deleted[c.params["message_id"]] = true
		}
	}
	if !deleted[fmt.Sprint(msg.ID)] || !deleted["7"] {
		t.Fatalf("passphrase or prompt not deleted: %v", deleted)
	}
	if !strings.Contains(lastParam(calls, "sendMessage", "reply_markup"), "v:new") {
		t.Error("outcome has no status button")
	}
	for _, text := range tg.sent(calls) {
		if strings.Contains(text, "Str0ng") {
			t.Fatalf("passphrase echoed back: %q", text)
		}
	}
	subs, err := st.SubmissionsBetween(ctx, b.userID, day(10, 19), day(10, 25))
	if err != nil || len(subs) != 2 {
		t.Fatalf("submissions = %+v, %v; want 2", subs, err)
	}
	if b.pending != nil || b.running {
		t.Fatal("state not reset after submit")
	}
}

func TestExpiredPassphraseIsDeletedNotUsed(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	b.pending = &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(-time.Second)}

	b.onMessage(context.Background(), replyDM("late passphrase", 7))
	if runner.passphrase != "" {
		t.Fatal("expired passphrase was used")
	}
	if countMethod(tg.take(), "deleteMessage") != 2 {
		t.Fatal("expired passphrase or prompt not deleted")
	}
}

// Запрос фразы не висит дольше срока: по таймеру он удаляется, а сообщение после этого фразой не считается
func TestPendingExpiresByTimer(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	p := &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.pending = p

	// Таймер от прежнего нажатия не трогает новое ожидание
	b.expirePending(&pendingSubmit{promptID: 6})
	if b.pending != p || len(tg.take()) != 0 {
		t.Fatal("stale timer touched the current prompt")
	}

	b.expirePending(p)
	calls := tg.take()
	if b.pending != nil || lastParam(calls, "deleteMessage", "message_id") != "7" {
		t.Fatalf("prompt not expired: %+v", calls)
	}
	if texts := tg.sent(calls); len(texts) != 1 || !strings.Contains(texts[0], "истекло") {
		t.Fatalf("expected expiry notice, got %q", texts)
	}
	b.onMessage(context.Background(), dm("late passphrase"))
	if runner.passphrase != "" {
		t.Fatal("message after expiry was used as passphrase")
	}
	tg.take()
}

// Повторное нажатие отправки заменяет запрос фразы: прежний удаляется
func TestSecondSubmitReplacesPrompt(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч", day(10, 19)), false)
	b.onMessage(ctx, dm("/submit"))
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	tg.take()

	b.onCallback(ctx, &models.CallbackQuery{
		ID: "cb", From: models.User{ID: b.cfg.OwnerID}, Data: fmt.Sprintf("s:%d:%s:0", saved.ID, hashText(saved.Text)),
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: activeView(t, b).MessageID}},
	})
	calls := tg.take()
	if lastParam(calls, "deleteMessage", "message_id") != "7" || b.pending == nil || b.pending.promptID == 7 {
		t.Fatalf("old prompt not replaced: %+v", calls)
	}
	latest := b.pending
	oldReply := replyDM("ответ на прежний запрос", 7)
	b.onMessage(ctx, oldReply)
	if calls := tg.take(); lastParam(calls, "deleteMessage", "message_id") != fmt.Sprint(oldReply.ID) || b.pending != latest || len(runner.jobs) != 0 {
		t.Fatalf("old reply was accepted or left in the chat: %+v", calls)
	}
	b.onMessage(ctx, dm("/status"))
	if calls := tg.take(); lastParam(calls, "sendRichMessage", "text") == "" || b.pending != latest || len(runner.jobs) != 0 {
		t.Fatalf("status request interfered with passphrase prompt: %+v", calls)
	}
	b.pending = nil
}

func TestSubmitPromptKeepsPreviewKeyboard(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч", day(10, 19)), false)
	b.onMessage(ctx, dm("/submit"))
	post, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf("s:%d:%s:0", post.ID, hashText(post.Text))
	if calls := tg.take(); !strings.Contains(lastParam(calls, "sendRichMessage", "reply_markup"), data) {
		t.Fatalf("submit preview did not offer the action: %+v", calls)
	}
	press := func() []apiCall {
		t.Helper()
		b.onCallback(ctx, &models.CallbackQuery{
			ID: "cb", From: models.User{ID: b.cfg.OwnerID}, Data: data,
			Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: activeView(t, b).MessageID}},
		})
		calls := tg.take()
		if countMethod(calls, "editMessageReplyMarkup") != 0 {
			t.Fatalf("submit preview lost its keyboard: %+v", calls)
		}
		return calls
	}
	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending != nil {
		t.Fatalf("failed prompt started passphrase handling: %+v", calls)
	}
	tg.mu.Lock()
	tg.sendsFail = false
	tg.mu.Unlock()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after failed prompt: %+v", calls)
	}
	b.onMessage(ctx, dm("/cancel"))
	tg.take()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after cancellation: %+v", calls)
	}
	b.expirePending(b.pending)
	tg.take()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after expiry: %+v", calls)
	}
	b.pending = nil
}

func TestAutoDeleteTimerChangesAreSilent(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	for _, seconds := range []int{604800, 86400, 0} {
		msg := dm("")
		msg.MessageAutoDeleteTimerChanged = &models.MessageAutoDeleteTimerChanged{MessageAutoDeleteTime: seconds}
		b.handle(context.Background(), nil, &models.Update{Message: msg})
		if calls := tg.take(); len(calls) != 0 {
			t.Fatalf("timer change to %d seconds triggered Telegram calls: %+v", seconds, calls)
		}
	}
}

func TestStrayTextAndUnknownCommandsAreDeleted(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	for _, text := range []string{"просто текст", "/whatever"} {
		b.onMessage(context.Background(), dm(text))
		if countMethod(tg.take(), "deleteMessage") != 1 {
			t.Errorf("%q was not deleted", text)
		}
	}
}

func TestWidgetProbe(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := context.Background()
	pending := &pendingSubmit{promptID: 7, expires: fixedClock().Add(-time.Minute)}
	b.pending = pending
	cmd := dm("/widgettest")
	b.onMessage(ctx, cmd)
	calls := tg.take()
	if len(calls) != 2 || calls[0].method != "sendWidget" || calls[1].method != "deleteMessage" {
		t.Fatalf("widget probe calls = %+v", calls)
	}
	if calls[0].params["chat_id"] != strconv.FormatInt(b.cfg.OwnerID, 10) || !strings.Contains(calls[0].params["html"], `<div class="days">`) {
		t.Fatalf("widget probe params = %+v", calls[0].params)
	}
	if b.pending != pending {
		t.Fatal("widget command consumed pending passphrase request")
	}

	tg.mu.Lock()
	tg.widgetDenied = true
	tg.mu.Unlock()
	b.onMessage(ctx, dm("/widgettest"))
	calls = tg.take()
	if countMethod(calls, "sendWidget") != 1 || !strings.Contains(lastParam(calls, "sendMessage", "text"), "400 Bad Request: INPUT_MEDIA_WIDGET_NOT_ALLOWED") {
		t.Fatalf("widget error was not reported: %+v", calls)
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

func TestStrangersAreIgnored(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	ctx := context.Background()
	b.pending = &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(time.Minute)}

	stranger := &models.Message{ID: 1, From: &models.User{ID: 666}, Chat: models.Chat{ID: 666}, Text: "/status"}
	b.onMessage(ctx, stranger)
	// Владелец пишет в группе, а не в личке
	b.onMessage(ctx, &models.Message{ID: 2, From: &models.User{ID: 42}, Chat: models.Chat{ID: -555}, Text: "фраза"})
	// Пост в чужом канале
	deliverPost(ctx, b, &models.Message{ID: 3, Chat: models.Chat{ID: -999}, Text: "19.10\nРабота - 8ч"}, false)

	if calls := tg.take(); len(calls) != 0 {
		t.Fatalf("bot reacted to strangers: %+v", calls)
	}
	if runner.passphrase != "" || b.pending == nil {
		t.Fatal("stranger's message was taken as passphrase")
	}

	b.onCallback(ctx, &models.CallbackQuery{ID: "cb", From: models.User{ID: 666}, Data: "s:1:x:1"})
	calls := tg.take()
	if len(calls) != 1 || calls[0].method != "answerCallbackQuery" {
		t.Fatalf("stranger's callback: %+v", calls)
	}
}

func TestCancelWhilePending(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	b.pending = &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(time.Minute)}

	b.onMessage(context.Background(), replyDM("/cancel", 7))
	if b.pending != nil || runner.passphrase != "" {
		t.Fatal("/cancel did not cancel or was taken as passphrase")
	}
	tg.take()
}

// Все запросы к Bot API идут через прокси из конфига, а его пароль не попадает в логи
func TestTelegramProxy(t *testing.T) {
	tg := &fakeTelegram{}
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") == "" {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		proxied.Add(1)
		tg.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	cfg, st, userID := testBotConfig(t)
	// Сам Bot API недоступен: без прокси бот не стартует
	cfg.ServerURL = "http://telegram.invalid"
	cfg.ProxyURL = secret.String("http://bot:s3cret@" + strings.TrimPrefix(proxy.URL, "http://"))
	b, err := New(cfg, st, weekdays{}, &fakeRunner{}, userID)
	if err != nil {
		t.Fatal(err)
	}
	if proxied.Load() == 0 || countMethod(tg.take(), "getMe") != 1 {
		t.Fatalf("getMe did not go through the proxy: proxied=%d", proxied.Load())
	}
	if got := b.redact("proxyconnect: http://bot:s3cret@host"); strings.Contains(got, "s3cret") {
		t.Fatalf("redact = %q", got)
	}

	cfg.ProxyURL = "ss://bot:s3cret@host:1"
	if _, err := New(cfg, st, weekdays{}, &fakeRunner{}, userID); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("bad proxy: err = %v", err)
	}
}

func TestSettingsRouting(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	b.handle(t.Context(), nil, &models.Update{Message: dm("/settings")})
	data := buttonCallback(t, lastParam(tg.take(), "sendMessage", "reply_markup"), "Выключить ежедневное")

	const cardID = 101
	b.handle(t.Context(), nil, &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "btn", From: models.User{ID: b.cfg.OwnerID}, Data: data,
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: cardID}},
	}})
	if id := lastParam(tg.take(), "editMessageText", "message_id"); id != strconv.Itoa(cardID) {
		t.Fatalf("settings callback edited message %q, want %d", id, cardID)
	}
}

// Меню видно в личке владельца, после ответа удаляются только команды предпросмотра
func TestCommandMenu(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	b.setCommands(context.Background())
	calls := tg.take()
	if countMethod(calls, "setMyCommands") != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	var set apiCall
	for _, c := range calls {
		if c.method == "setMyCommands" {
			set = c
		}
	}
	if !strings.Contains(set.params["scope"], `"type":"chat"`) ||
		!strings.Contains(set.params["scope"], fmt.Sprintf(`"chat_id":%d`, b.cfg.OwnerID)) {
		t.Errorf("scope = %s", set.params["scope"])
	}
	var menu []models.BotCommand
	if err := json.Unmarshal([]byte(set.params["commands"]), &menu); err != nil {
		t.Fatal(err)
	}
	if len(menu) != len(commands) {
		t.Fatalf("menu = %+v", menu)
	}

	for _, c := range menu {
		if c.Command != "help" && !strings.Contains(helpText, "/"+c.Command) {
			t.Errorf("/%s is not in /help", c.Command)
		}
		message := dm("/" + c.Command)
		b.onMessage(context.Background(), message)
		calls := tg.take()
		deleted := lastParam(calls, "deleteMessage", "message_id") == fmt.Sprint(message.ID)
		if want := c.Command == "status" || c.Command == "submit"; deleted != want {
			t.Errorf("/%s deleted = %v, want %v", c.Command, deleted, want)
		}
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
		b.onCallback(ctx, &models.CallbackQuery{
			ID: "cb", From: models.User{ID: b.cfg.OwnerID}, Data: data,
			Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: messageID}},
		})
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

func lastParam(calls []apiCall, method, param string) string {
	v := ""
	for _, c := range calls {
		if c.method == method {
			if param == "text" {
				v = c.text()
				continue
			}
			v = c.params[param]
		}
	}
	return v
}

// День, поставленный в Jira руками, бот запоминает: превью считает его записанным, а расхождение с постом
// видно в итоге отправки
func TestWorklogFoundInJiraIsRemembered(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	runner.inJira = map[string]time.Duration{"2026-10-19": 6 * time.Hour}

	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч\n\n20.10\nРабота - 8ч", day(10, 19)), false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	tg.take()

	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.onMessage(ctx, replyDM("Str0ng-Passphrase-XYZ", 7))
	outcome := strings.Join(tg.sent(tg.take()), "\n")
	if !strings.Contains(outcome, "уже было в Jira вручную, пропущено. ⚠️ В Jira 6ч, в посте 8ч") {
		t.Fatalf("outcome does not show the mismatch:\n%s", outcome)
	}

	subs, err := st.SubmissionsBetween(ctx, b.userID, day(10, 19), day(10, 25))
	if err != nil || len(subs) != 2 || !subs[0].Manual || subs[0].Duration != 6*time.Hour || subs[1].Manual {
		t.Fatalf("submissions = %+v, %v", subs, err)
	}

	b.onMessage(ctx, dm("/status"))
	preview := strings.Join(tg.sent(tg.take()), "\n")
	if strings.Contains(preview, "К записи в Jira") || !strings.Contains(preview, "<tr><td><code>Пн&#160;19.10&#160;· 8ч&#160;&#160;</code>⚠️ вручную · в Jira 6ч</td></tr>") {
		t.Fatalf("manual day is not counted as written or its mismatch is hidden:\n%s", preview)
	}

	// Правка поста по такому дню - то же предупреждение, что и для записей бота
	deliverPost(ctx, b, edit(&models.Message{ID: int(saved.MessageID), Chat: models.Chat{ID: saved.ChatID}},
		"19.10\nРабота - 7ч\n\n20.10\nРабота - 8ч", day(10, 21)), true)
	if warn := strings.Join(tg.sent(tg.take()), "\n"); !strings.Contains(warn, "в Jira вручную 6ч, в посте теперь 7ч") {
		t.Fatalf("no warning for the manual day:\n%s", warn)
	}
}

// Часть дня уже в Jira: в отправку уходит только недостающий worklog, записанный не трогается
func TestSubmitOnlyMissingWorklogOfPartialDay(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("20.10\nРабота - 6ч\n\nXYZ-101\n20.10\nСозвон - 2ч", day(10, 20)), false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSubmission(ctx, store.Submission{
		UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, 20),
		Duration: 6 * time.Hour, Comment: "Работа - 6ч", WorklogID: 1, PeriodID: 228,
	}); err != nil {
		t.Fatal(err)
	}
	b.onMessage(ctx, dm("/submit"))
	tg.take()
	live := liveID(t, b)

	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.onMessage(ctx, replyDM("Str0ng-Passphrase-XYZ", 7))
	calls := tg.take()
	// После отправки живой предпросмотр показывает свежее состояние на месте
	const writtenTuesday = "<tr><td><code>Вт&#160;20.10&#160;· 8ч&#160;&#160;</code>☑️</td></tr>"
	if lastParam(calls, "editMessageText", "message_id") != live || !strings.Contains(lastParam(calls, "editMessageText", "text"), writtenTuesday) {
		t.Fatalf("live preview not refreshed after submit: %+v", calls)
	}
	if len(runner.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(runner.jobs))
	}
	got := runner.jobs[0].Worklogs
	if len(got) != 1 || got[0].IssueKey != "XYZ-101" || got[0].Duration != 2*time.Hour || !got[0].Date.Equal(day(10, 20)) {
		t.Fatalf("job worklogs = %+v, want only XYZ-101 20.10 2ч", got)
	}

	b.onMessage(ctx, dm("/status"))
	if preview := strings.Join(tg.sent(tg.take()), "\n"); !strings.Contains(preview, writtenTuesday) || strings.Contains(preview, "К записи") {
		t.Fatalf("day is not fully written after submit:\n%s", preview)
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

func TestBotButtonMovesToNewWeek(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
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

	restarted, err := New(b.cfg, st, weekdays{}, runner, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b = restarted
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
	b, tg, runner, st := newTelegramBot(t)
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

	restarted, err := New(b.cfg, st, weekdays{}, runner, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b = restarted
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

// deliverPost подаёт публикации и правки через общий обработчик обновлений
func deliverPost(ctx context.Context, b *Bot, post *models.Message, edited bool) {
	u := &models.Update{ChannelPost: post}
	if edited {
		u = &models.Update{EditedChannelPost: post}
	}
	b.handle(ctx, nil, u)
}

func activeView(t *testing.T, b *Bot) store.ActiveWeekView {
	t.Helper()
	view, err := b.store.ActiveWeekView(t.Context(), b.userID)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

const (
	noWeekPostText    = "Поста текущей недели в канале пока нет"
	emptyWeekPostText = "Пост недели найден, записей пока нет"
	archiveButtonText = "📋 Итог недели"
)

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:5])
}
