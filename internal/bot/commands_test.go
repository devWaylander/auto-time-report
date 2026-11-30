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
	b.handle(t.Context(), nil, &models.Update{Message: dm("/settings")})
	data := buttonCallback(t, lastParam(tg.take(), "sendMessage", "reply_markup"), "Выключить ежедневное")

	const cardID = 101
	pressButton(t.Context(), b, cardID, data)
	calls := tg.take()
	if id := lastParam(calls, "editMessageText", "message_id"); id != strconv.Itoa(cardID) {
		t.Fatalf("settings callback edited message %q, want %d", id, cardID)
	}
	hide := buttonCallback(t, lastParam(calls, "editMessageText", "reply_markup"), "✖️ Скрыть")
	pressButton(t.Context(), b, cardID, hide)
	if id := lastParam(tg.take(), "deleteMessage", "message_id"); id != strconv.Itoa(cardID) {
		t.Fatalf("hide deleted message %q, want settings card %d", id, cardID)
	}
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
