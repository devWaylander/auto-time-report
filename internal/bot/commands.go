package bot

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/week"
	"github.com/devWaylander/auto-time-report/internal/bot/widget"
)

func (b *Bot) onMessage(ctx context.Context, msg *models.Message) {
	if !b.fromOwner(msg) || msg.MessageAutoDeleteTimerChanged != nil {
		return
	}
	text := strings.TrimSpace(msg.Text)
	cmd, args, _ := strings.Cut(text, " ")
	cmd, _, _ = strings.Cut(cmd, "@")
	args = strings.TrimSpace(args)
	if id, archive := strings.CutPrefix(args, week.ArchiveStartPrefix); cmd == "/start" && archive {
		b.Weeks.OpenArchive(ctx, msg, id)
		return
	}
	if cmd == "/widgettest" && args == "" {
		b.testWidget(ctx, msg)
		return
	}
	if b.takePassphrase(ctx, msg) {
		return
	}
	if !strings.HasPrefix(text, "/") {
		// Обычный текст боту не нужен. Если это опоздавшая пароль-фраза, ей нельзя висеть в чате
		if err := b.chat.Delete(ctx, msg.Chat.ID, msg.ID); err != nil {
			slog.Error("delete stray message", "error", err)
		}
		b.chat.Notify(ctx, "🧹 Сообщение удалено: бот понимает только команды и кнопки. "+
			"Если это была пароль-фраза - нужна повторная отправка\n/help - список команд")
		return
	}

	switch cmd {
	case "/start", "/help":
		b.chat.Notify(ctx, helpText)
	case "/status", "/submit":
		if b.Weeks.SendPreview(ctx, cmd == "/submit") {
			if err := b.chat.Delete(ctx, msg.Chat.ID, msg.ID); err != nil {
				slog.Warn("delete preview command", "error", err)
			}
		}
	case "/cancel":
		b.cancelPending(ctx)
	case "/unlock":
		b.cmdUnlock(ctx)
	default:
		if b.settings.HandleCommand(ctx, cmd, args, msg.ID) {
			return
		}
		// Неизвестная "команда" может оказаться пароль-фразой, которая начинается со слэша
		if err := b.chat.Delete(ctx, msg.Chat.ID, msg.ID); err != nil {
			slog.Error("delete unknown command", "error", err)
		}
		b.chat.Notify(ctx, "🧹 Неизвестная команда, сообщение удалено\n/help - список команд")
	}
}

func (b *Bot) onCallback(ctx context.Context, cq *models.CallbackQuery) {
	msg := cq.Message.Message
	if cq.From.ID != b.cfg.OwnerID || (msg != nil && msg.Chat.ID != b.cfg.OwnerID) {
		b.chat.Answer(ctx, cq, "Нет доступа", false)
		return
	}
	var messageID int
	if msg != nil {
		messageID = msg.ID
	}

	if b.settings.HandleCallback(ctx, cq, messageID) || b.Weeks.HandleCallback(ctx, cq, messageID, b) {
		return
	}
	b.chat.Answer(ctx, cq, "Кнопка устарела", false)
}

// command - команда бота. Из этого списка собираются /help и меню команд в Telegram, которое бот
// выставляет при каждом старте: новую команду достаточно добавить сюда и в switch выше
type command struct {
	name    string // без слэша
	example string // аргументы для примера в /help
	about   string // описание: в меню Telegram и в /help
	more    string // дополнение для /help
}

var commands = []command{
	{name: "status", about: "предпросмотр недели"},
	{name: "submit", about: "предпросмотр с кнопками отправки в Jira"},
	{name: "settings", about: "напоминания и пауза"},
	{name: "daily", example: "19:30", about: "время ежедневного напоминания"},
	{name: "weekly", example: "пт 16:00", about: "день и время недельного предпросмотра"},
	{name: "deadline", example: "14:00", about: "время напоминания к середине и концу месяца"},
	{name: "vacation", example: "27.10-31.10", about: "отпуск без напоминаний", more: ", /vacation off - отменить"},
	{name: "cancel", about: "отменить ожидание пароль-фразы"},
	{name: "unlock", about: "снять блокировку после ошибки доступа"},
	{name: "help", about: "список команд"},
}

var helpText = func() string {
	var b strings.Builder
	b.WriteString("<b>Команды</b>\n\n")
	b.WriteString("Пост недели ведётся в канале как обычно: бот видит каждую правку и пишет сюда об ошибках\n\n")
	for _, c := range commands {
		if c.name == "help" {
			continue
		}
		fmt.Fprintf(&b, "/%s", c.name)
		if c.example != "" {
			fmt.Fprintf(&b, " %s", c.example)
		}
		fmt.Fprintf(&b, " - %s%s\n", c.about, c.more)
	}
	b.WriteString("\nПароль-фраза - <b>только</b> в ответ на запрос бота")
	return b.String()
}()

// setCommands выставляет меню команд только в личке владельца: посторонний не увидит даже списка
func (b *Bot) setCommands(ctx context.Context) {
	menu := make([]models.BotCommand, len(commands))
	for i, c := range commands {
		desc := c.about
		if c.example != "" {
			desc += ", например /" + c.name + " " + c.example
		}
		menu[i] = models.BotCommand{Command: c.name, Description: desc}
	}
	_, err := b.chat.API.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{
		Commands: menu,
		Scope:    &models.BotCommandScopeChat{ChatID: b.cfg.OwnerID},
	})
	if err != nil {
		slog.Warn("set bot commands", "error", b.chat.Redact(err.Error()))
	}
}

func (b *Bot) testWidget(ctx context.Context, msg *models.Message) {
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err := widget.Probe(probeCtx, b.httpClient, b.cfg.ServerURL, b.cfg.Token, b.cfg.OwnerID)
	cancel()
	if err != nil {
		b.chat.Notify(ctx, "Ответ <code>sendWidget</code>\n<code>"+html.EscapeString(b.chat.Redact(err.Error()))+"</code>")
		return
	}
	if err := b.chat.Delete(ctx, msg.Chat.ID, msg.ID); err != nil {
		slog.Warn("delete widget test command", "error", err)
	}
}
