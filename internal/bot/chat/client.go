// Package chat отправляет и редактирует сообщения в Telegram
package chat

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/week/card"
)

const HideCallback = "x"

func HideButton() models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: "✖️ Скрыть", CallbackData: HideCallback}
}

func HideCommandButton(commandID int) models.InlineKeyboardButton {
	button := HideButton()
	if commandID > 0 {
		button.CallbackData += ":" + strconv.Itoa(commandID)
	}
	return button
}

// HiddenCommandID берёт ID команды из клавиатуры самой карточки, которую вернул Telegram
func HiddenCommandID(msg *models.Message) int {
	if msg == nil || msg.ReplyMarkup == nil {
		return 0
	}
	for _, row := range msg.ReplyMarkup.InlineKeyboard {
		for _, button := range row {
			if raw, ok := strings.CutPrefix(button.CallbackData, HideCallback+":"); ok {
				id, err := strconv.Atoi(raw)
				if err == nil && id > 0 && id < msg.ID {
					return id
				}
			}
		}
	}
	return 0
}

type Client struct {
	API       *tgbot.Bot
	OwnerID   int64
	Collapsed bool
	Redact    func(string) string
}

// Send пишет владельцу в личку с разметкой карточки
func (b *Client) Send(ctx context.Context, text string, markup models.ReplyMarkup) (*models.Message, error) {
	if rich := card.RichMessage(text, b.Collapsed); rich != nil {
		msg, err := b.API.SendRichMessage(ctx, &tgbot.SendRichMessageParams{
			ChatID: b.OwnerID, RichMessage: *rich, ReplyMarkup: markup,
		})
		if err != nil {
			return nil, errors.New(b.Redact(err.Error()))
		}
		return msg, nil
	}
	msg, err := b.API.SendMessage(ctx, &tgbot.SendMessageParams{
		ChatID:             b.OwnerID,
		Text:               text,
		ParseMode:          models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: tgbot.True()},
		ReplyMarkup:        markup,
	})
	if err != nil {
		return nil, errors.New(b.Redact(err.Error()))
	}
	return msg, nil
}

// Notify отправляет сообщение владельцу и пишет в журнал ошибку доставки
func (b *Client) Notify(ctx context.Context, text string) {
	if _, err := b.Send(ctx, text, nil); err != nil {
		slog.Error("send message", "error", err)
	}
}

// EditOrLog обновляет сообщение и пишет в журнал ошибку редактирования
func (b *Client) EditOrLog(ctx context.Context, messageID int, text string, markup models.ReplyMarkup) {
	if err := b.Edit(ctx, messageID, text, markup); err != nil {
		slog.Error("edit message", "error", err)
	}
}

// Edit меняет текст сообщения в личке. Тот же текст - не ошибка
func (b *Client) Edit(ctx context.Context, messageID int, text string, markup models.ReplyMarkup) error {
	params := &tgbot.EditMessageTextParams{
		ChatID:             b.OwnerID,
		MessageID:          messageID,
		Text:               text,
		ParseMode:          models.ParseModeHTML,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: tgbot.True()},
		ReplyMarkup:        markup,
	}
	if rich := card.RichMessage(text, b.Collapsed); rich != nil {
		params.Text = ""
		params.ParseMode = ""
		params.LinkPreviewOptions = nil
		params.RichMessage = rich
	}
	_, err := b.API.EditMessageText(ctx, params)
	if err != nil && !strings.Contains(err.Error(), "message is not modified") {
		return errors.New(b.Redact(err.Error()))
	}
	return nil
}

func (b *Client) Delete(ctx context.Context, chatID int64, messageID int) error {
	_, err := b.API.DeleteMessage(ctx, &tgbot.DeleteMessageParams{ChatID: chatID, MessageID: messageID})
	if err != nil {
		return errors.New(b.Redact(err.Error()))
	}
	return nil
}

func (b *Client) Answer(ctx context.Context, cq *models.CallbackQuery, text string, alert bool) {
	_, err := b.API.AnswerCallbackQuery(ctx, &tgbot.AnswerCallbackQueryParams{
		CallbackQueryID: cq.ID, Text: text, ShowAlert: alert,
	})
	if err != nil {
		slog.Error("answer callback", "error", b.Redact(err.Error()))
	}
}
