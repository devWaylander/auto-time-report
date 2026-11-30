// Package bot - Telegram-интерфейс: читает пост недели из канала, показывает превью, принимает
// пароль-фразу и запускает отправку. Общается только с владельцем, всех остальных молча игнорирует
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/bot/miniapp"
	"github.com/devWaylander/auto-time-report/internal/bot/settings"
	"github.com/devWaylander/auto-time-report/internal/bot/week"
	"github.com/devWaylander/auto-time-report/internal/config"
	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/secret"
	"github.com/devWaylander/auto-time-report/internal/store"
)

// Runner - корпоративная часть: расшифровка доступов, VPN, Jira. Сейчас это corp.Runner в том же процессе,
// но бот завязан только на интерфейс, чтобы её можно было вынести на другую машину
type Runner interface {
	Run(ctx context.Context, passphrase []byte, job corp.Job, hooks corp.Hooks) (corp.Outcome, error)
}

type Config struct {
	WeekClosed   chan<- struct{} // разбудить планировщик после закрытия предыдущей недели
	Token        secret.String
	OwnerID      int64
	ChannelID    int64
	DefaultIssue string
	Location     *time.Location
	// Адрес Bot API; пусто - api.telegram.org. Нужен тестам и для своего Bot API сервера
	ServerURL string
	// Прокси для запросов к Bot API; пусто - напрямую
	ProxyURL   secret.String
	MiniAppURL *url.URL
}

const (
	passphraseTimeout = 2 * time.Minute
	// Не больше стольких попыток отправки за час: каждая попытка - пуш MFA и логин в домен
	maxAttemptsPerHour = 3
)

type Bot struct {
	// clock подменяется в тестах
	clock      func() time.Time
	httpClient *http.Client
	cfg        Config
	store      *store.Store
	runner     Runner
	userID     int64

	Weeks    *week.Service
	MiniApp  http.Handler
	chat     *chat.Client
	settings *settings.Handler
	// Идущая отправка: при остановке её нужно дождаться, чтобы туннель погас
	inflight sync.WaitGroup

	mu       sync.Mutex
	pending  *pendingSubmit
	running  bool
	locked   bool
	attempts []time.Time
	// Когда последний раз предупреждали, что токеном бота пользуется кто-то ещё
	conflictAlertAt time.Time
}

func New(cfg Config, st *store.Store, cal week.Calendar, runner Runner, userID int64) (*Bot, error) {
	client := &http.Client{Timeout: time.Minute}
	b := &Bot{clock: time.Now, httpClient: client, cfg: cfg, store: st, runner: runner, userID: userID}
	opts := []tgbot.Option{
		tgbot.WithDefaultHandler(b.handle),
		tgbot.WithErrorsHandler(b.onError),
		tgbot.WithHTTPClient(time.Minute, client),
		tgbot.WithAllowedUpdates(tgbot.AllowedUpdates{
			"message", "channel_post", "edited_channel_post", "callback_query",
		}),
	}
	if cfg.ServerURL != "" {
		opts = append(opts, tgbot.WithServerURL(cfg.ServerURL))
	}
	if cfg.ProxyURL != "" {
		proxy, err := config.ParseProxyURL(cfg.ProxyURL.Reveal())
		if err != nil {
			return nil, fmt.Errorf("telegram proxy: %w", err)
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = http.ProxyURL(proxy)
		client.Transport = tr
	}
	api, err := tgbot.New(cfg.Token.Reveal(), opts...)
	if err != nil {
		return nil, errors.New(b.redact(fmt.Sprintf("telegram: %v", err)))
	}
	b.chat = &chat.Client{API: api, OwnerID: cfg.OwnerID, Collapsed: cfg.MiniAppURL != nil, Redact: b.redact}
	b.Weeks, err = week.New(week.Config{
		ChannelID: cfg.ChannelID, DefaultIssue: cfg.DefaultIssue, MiniAppURL: cfg.MiniAppURL, WeekClosed: cfg.WeekClosed,
	}, st, userID, cal, b.chat, b.now)
	if err != nil {
		return nil, err
	}
	b.settings = settings.New(st, userID, b.chat, b.now)
	b.MiniApp = &miniapp.Handler{URL: cfg.MiniAppURL, OwnerID: cfg.OwnerID, Token: cfg.Token, Now: b.now, Preview: b.Weeks.PreviewText}
	return b, nil
}

// Start слушает Telegram, пока не отменят контекст
func (b *Bot) Start(ctx context.Context) {
	b.setCommands(ctx)
	b.chat.API.Start(ctx)
}

// Wait ждёт окончания идущей отправки: при остановке она гасит туннель
func (b *Bot) Wait() {
	b.inflight.Wait()
}

// Ping проверяет связь с Telegram
func (b *Bot) Ping(ctx context.Context) error {
	if _, err := b.chat.API.GetMe(ctx); err != nil {
		return errors.New(b.redact(err.Error()))
	}
	return nil
}

func (b *Bot) handle(ctx context.Context, _ *tgbot.Bot, u *models.Update) {
	// Апдейты не логируем: в них может быть пароль-фраза и содержимое постов
	switch {
	case u.ChannelPost != nil:
		b.Weeks.HandlePost(ctx, u.ChannelPost, false)
	case u.EditedChannelPost != nil:
		b.Weeks.HandlePost(ctx, u.EditedChannelPost, true)
	case u.CallbackQuery != nil:
		b.onCallback(ctx, u.CallbackQuery)
	case u.Message != nil:
		b.onMessage(ctx, u.Message)
	}
}

// fromOwner - личное сообщение от владельца; всё остальное бот не видит
func (b *Bot) fromOwner(msg *models.Message) bool {
	return msg.From != nil && msg.From.ID == b.cfg.OwnerID && msg.Chat.ID == b.cfg.OwnerID
}

func (b *Bot) onError(err error) {
	msg := b.redact(err.Error())
	if strings.Contains(msg, "decode update") {
		// Библиотека кладёт в эту ошибку сырой апдейт, а в нём может быть пароль-фраза
		msg = "failed to decode update"
	}
	slog.Error("telegram", "error", msg)

	// 409 Conflict: getUpdates вызывает ещё кто-то с тем же токеном
	if !errors.Is(err, tgbot.ErrorConflict) && !strings.Contains(strings.ToLower(msg), "conflict") {
		return
	}
	b.mu.Lock()
	if time.Since(b.conflictAlertAt) < time.Hour {
		b.mu.Unlock()
		return
	}
	b.conflictAlertAt = time.Now()
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b.chat.Notify(ctx, "🚨 Токеном бота пользуется ещё кто-то (Telegram вернул 409 Conflict)\n"+
		"Если это не второй запуск бота - токен перевыпустить в @BotFather, пароль-фразу до выяснения не отправлять")
}

// redact убирает токен бота из текста: библиотека кладёт URL с токеном в ошибки сети
func (b *Bot) redact(s string) string {
	if token := b.cfg.Token.Reveal(); token != "" {
		s = strings.ReplaceAll(s, token, "***")
	}
	if u, err := config.ParseProxyURL(b.cfg.ProxyURL.Reveal()); err == nil {
		if pass, ok := u.User.Password(); ok && pass != "" {
			s = strings.ReplaceAll(s, pass, "***")
		}
	}
	return s
}

func (b *Bot) now() time.Time {
	return b.clock().In(b.cfg.Location)
}
