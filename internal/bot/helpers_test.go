package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/store"
	"github.com/devWaylander/auto-time-report/internal/store/storetest"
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

func restartTestBot(t *testing.T, previous *Bot) *Bot {
	t.Helper()
	b, err := New(previous.cfg, previous.store, weekdays{}, previous.runner, previous.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.clock = previous.clock
	return b
}

func withLinkedChannel(c *Config) { c.ChannelID = -1001234567890 }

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

var nextMessageID = 100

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

// deliverPost подаёт публикации и правки через общий обработчик обновлений
func deliverPost(ctx context.Context, b *Bot, post *models.Message, edited bool) {
	u := &models.Update{ChannelPost: post}
	if edited {
		u = &models.Update{EditedChannelPost: post}
	}
	b.handle(ctx, nil, u)
}

func pressButton(ctx context.Context, b *Bot, messageID int, data string) {
	b.handle(ctx, nil, &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "cb", From: models.User{ID: b.cfg.OwnerID}, Data: data,
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{ID: messageID, Chat: models.Chat{ID: b.cfg.OwnerID}}},
	}})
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

func latestText(t *testing.T, b *Bot) string {
	t.Helper()
	p, err := b.store.LatestWeekPost(context.Background(), b.userID)
	if err != nil {
		t.Fatal(err)
	}
	return p.Text
}

func activeView(t *testing.T, b *Bot) store.ActiveWeekView {
	t.Helper()
	view, err := b.store.ActiveWeekView(t.Context(), b.userID)
	if err != nil {
		t.Fatal(err)
	}
	return view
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

const (
	noWeekPostText    = "📝 Поста текущей недели в канале пока нет"
	emptyWeekPostText = "Пост недели найден, записей пока нет"
	archiveButtonText = "📋 Итог недели"
)

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:5])
}
