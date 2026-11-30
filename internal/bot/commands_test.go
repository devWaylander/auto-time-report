package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
)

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

func TestSettingsRouting(t *testing.T) {
	b, tg, _, _ := newTelegramBot(t)
	ctx := t.Context()
	open := func(id int) string {
		msg := dm("/settings")
		msg.ID = id
		b.handle(ctx, nil, &models.Update{Message: msg})
		calls := tg.take()
		if countMethod(calls, "deleteMessage") != 0 {
			t.Fatal("opening settings deleted the command")
		}
		return lastParam(calls, "sendMessage", "reply_markup")
	}
	press := func(id int, keyboard, data string) []apiCall {
		t.Helper()
		msg := &models.Message{ID: id, Chat: models.Chat{ID: b.cfg.OwnerID}}
		if err := json.Unmarshal([]byte(keyboard), &msg.ReplyMarkup); err != nil {
			t.Fatal(err)
		}
		b.handle(ctx, nil, &models.Update{CallbackQuery: &models.CallbackQuery{
			ID: "btn", From: models.User{ID: b.cfg.OwnerID}, Data: data,
			Message: models.MaybeInaccessibleMessage{Message: msg},
		}})
		return tg.take()
	}
	checkDeleted := func(calls []apiCall, want ...string) {
		t.Helper()
		var ids []string
		for _, c := range calls {
			if c.method == "deleteMessage" {
				ids = append(ids, c.params["message_id"])
			}
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("deleted %v, want %v", ids, want)
		}
	}

	first, second := open(20), open(50)
	calls := press(31, first, buttonCallback(t, first, "Выключить ежедневное"))
	checkDeleted(calls)
	if id := lastParam(calls, "editMessageText", "message_id"); id != "31" {
		t.Fatalf("settings callback edited message %q, want 31", id)
	}
	first = lastParam(calls, "editMessageText", "reply_markup")
	b = restartTestBot(t, b)
	const hide = "✖️ Скрыть"
	firstHide, secondHide := buttonCallback(t, first, hide), buttonCallback(t, second, hide)
	checkDeleted(press(67, second, firstHide))
	checkDeleted(press(31, first, firstHide), "20", "31")

	// При временном сбое Telegram карточка остаётся с кнопкой для повторной попытки
	tg.mu.Lock()
	tg.temporaryFailure = "deleteMessage"
	tg.mu.Unlock()
	calls = press(67, second, secondHide)
	checkDeleted(calls, "50")
	if !strings.Contains(lastParam(calls, "answerCallbackQuery", "text"), "повторить") {
		t.Fatalf("unexpected callback answer: %+v", calls)
	}
	tg.mu.Lock()
	tg.temporaryFailure = ""
	tg.mu.Unlock()
	checkDeleted(press(67, second, secondHide), "50", "67")

	// У карточек до обновления связь с командой отсутствует
	pressButton(ctx, b, 82, "x")
	checkDeleted(tg.take(), "82")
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
