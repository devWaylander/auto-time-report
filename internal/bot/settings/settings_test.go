package settings

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/store"
	"github.com/devWaylander/auto-time-report/internal/store/storetest"
)

func TestSettingsReminderButtonsSetDisplayedValue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		row    int
		legacy string
		value  func(store.Settings) bool
	}{
		{"ежедневное", 0, "set:daily", func(st store.Settings) bool { return st.DailyEnabled }},
		{"недельное", 1, "set:weekly", func(st store.Settings) bool { return st.WeeklyEnabled }},
		{"напоминание о таймшите", 2, "set:deadline", func(st store.Settings) bool { return st.DeadlineEnabled }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			handler, requests := newSettingsHandler(t)
			readButton := func(method string) models.InlineKeyboardButton {
				t.Helper()
				var markup models.InlineKeyboardMarkup
				if err := json.Unmarshal([]byte(requests[method].Get("reply_markup")), &markup); err != nil {
					t.Fatal(err)
				}
				if len(markup.InlineKeyboard) <= tc.row || len(markup.InlineKeyboard[tc.row]) == 0 {
					t.Fatalf("settings button is missing: %+v", markup)
				}
				return markup.InlineKeyboard[tc.row][0]
			}
			openSettings := func() models.InlineKeyboardButton {
				t.Helper()
				clear(requests)
				if !handler.HandleCommand(ctx, "/settings", "", 1) {
					t.Fatal("/settings command was not handled")
				}
				return readButton("sendMessage")
			}
			press := func(id int, data string) {
				t.Helper()
				clear(requests)
				if !handler.HandleCallback(ctx, &models.CallbackQuery{ID: "btn", Data: data}, id) {
					t.Fatalf("unhandled callback %q", data)
				}
			}
			checkEnabled := func(want bool) {
				t.Helper()
				settings, err := handler.store.Settings(ctx, handler.userID)
				if err != nil || tc.value(settings) != want {
					t.Fatalf("reminder enabled = %t, want %t, err = %v", tc.value(settings), want, err)
				}
			}

			older := openSettings()
			newer := openSettings()
			if older.Text != "Выключить "+tc.name || newer.Text != older.Text {
				t.Fatalf("expected two disable buttons: %+v and %+v", older, newer)
			}
			press(103, newer.CallbackData)
			checkEnabled(false)
			press(102, older.CallbackData)
			checkEnabled(false)

			press(101, tc.legacy)
			checkEnabled(false)
			if got := requests["answerCallbackQuery"].Get("text"); got != "Кнопка устарела" {
				t.Fatalf("legacy button response = %q", got)
			}
			enable := readButton("editMessageText")
			if enable.Text != "Включить "+tc.name {
				t.Fatalf("legacy card was not updated: %+v", enable)
			}
			press(101, enable.CallbackData)
			checkEnabled(true)
			press(101, enable.CallbackData)
			checkEnabled(true)
		})
	}
}

func TestDeadlineCommand(t *testing.T) {
	b, requests := newSettingsHandler(t)
	for _, tc := range []struct{ input, want string }{{"25:00", "14:00"}, {"13:30", "13:30"}} {
		if !b.HandleCommand(t.Context(), "/deadline", tc.input, 1) {
			t.Fatal("/deadline not handled")
		}
		b.HandleCommand(t.Context(), "/settings", "", 2)
		if text := requests["sendMessage"].Get("text"); !strings.Contains(text, "вкл · "+tc.want) {
			t.Fatalf("/deadline %s: settings = %q", tc.input, text)
		}
	}
}

func TestParseVacation(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	tests := []struct {
		in         string
		today      time.Time
		start, end string
		wantErr    bool
	}{
		{in: "27.10-31.10", today: day(10, 20), start: "2026-10-27", end: "2026-10-31"},
		{in: "28.12 - 05.01", today: day(12, 1), start: "2026-12-28", end: "2027-01-05"},
		{in: "05.01-10.01", today: day(12, 20), start: "2027-01-05", end: "2027-01-10"},
		{in: "19.10-21.10", today: day(10, 20), start: "2026-10-19", end: "2026-10-21"},
		{in: "31.02-05.03", today: day(1, 10), wantErr: true},
		{in: "01.01-01.06", today: day(1, 10), wantErr: true},
		{in: "завтра", today: day(1, 10), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			start, end, err := parseVacation(tt.in, tt.today)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v-%v", start, end)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if start.Format("2006-01-02") != tt.start || end.Format("2006-01-02") != tt.end {
				t.Fatalf("got %s-%s, want %s-%s", start.Format("2006-01-02"), end.Format("2006-01-02"), tt.start, tt.end)
			}
		})
	}
}

func newSettingsHandler(t *testing.T) (*Handler, telegramRequests) {
	t.Helper()
	st, err := store.Open(t.Context(), storetest.NewDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ownerID = 42
	user, err := st.EnsureUser(t.Context(), ownerID)
	if err != nil {
		t.Fatal(err)
	}
	requests := telegramRequests{}
	api, err := tgbot.New("123:test", tgbot.WithSkipGetMe(), tgbot.WithHTTPClient(time.Minute, requests))
	if err != nil {
		t.Fatal(err)
	}
	client := &chat.Client{API: api, OwnerID: ownerID, Redact: func(s string) string { return s }}
	return New(st, user.ID, client, time.Now), requests
}

// telegramRequests сохраняет параметры последнего вызова каждого метода Bot API
type telegramRequests map[string]url.Values

func (calls telegramRequests) Do(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		return nil, err
	}
	method := path.Base(r.URL.Path)
	calls[method] = r.PostForm
	var body string
	switch method {
	case "sendMessage", "editMessageText":
		body = `{"ok":true,"result":{}}`
	case "answerCallbackQuery":
		body = `{"ok":true,"result":true}`
	default:
		return nil, fmt.Errorf("unexpected method %s", method)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}
