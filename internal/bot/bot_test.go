package bot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/secret"
)

func TestRedact(t *testing.T) {
	b := &Bot{cfg: Config{Token: "123:secret-token"}}
	got := b.redact(`Post "https://api.telegram.org/bot123:secret-token/getUpdates": EOF`)
	if strings.Contains(got, "secret-token") {
		t.Fatalf("token leaked: %s", got)
	}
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
