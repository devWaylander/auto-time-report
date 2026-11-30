package week

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/parser"
	"github.com/devWaylander/auto-time-report/internal/store"
)

// HandlePost следит за постом текущей недели и принимает новый пост с её датой даже с ошибками
func (b *Service) HandlePost(ctx context.Context, msg *models.Message, edited bool) {
	if msg.Chat.ID != b.cfg.ChannelID || msg.Text == "" {
		return
	}
	// Обработчики работают параллельно: апдейты канала разбираем по одному, чтобы решения не перемешались
	b.postMu.Lock()
	defer b.postMu.Unlock()

	post := store.WeekPost{
		UserID:    b.userID,
		ChatID:    msg.Chat.ID,
		MessageID: int64(msg.ID),
		Text:      msg.Text,
		PostedAt:  time.Unix(int64(msg.Date), 0),
	}
	if edited && msg.EditDate != 0 {
		post.EditedAt = time.Unix(int64(msg.EditDate), 0)
	}

	known, err := b.store.WeekPostByMessage(ctx, post.ChatID, post.MessageID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("find week post", "error", err)
		return
	}
	if known.ID == 0 && !parser.LooksLikePost(post.Text) {
		return
	}
	if known.ID != 0 && !b.isCurrentWeek(known) && (known.ArchiveText != "" || known.Workflow == "legacy") {
		return
	}
	unclosed, err := b.unclosedWeek(ctx)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.Error("find unclosed week", "error", err)
		return
	}
	if known.ID != 0 && !b.isCurrentWeek(known) && known.ID != unclosed.ID && known.Workflow != "waiting" {
		return
	}
	waiting := unclosed.ID != 0 && unclosed.ID != known.ID
	if waiting {
		post.Workflow = "waiting"
		if msg.ReplyMarkup != nil {
			base, err := json.Marshal(msg.ReplyMarkup)
			if err != nil {
				slog.Error("encode deferred post keyboard", "error", err)
				return
			}
			post.BotButtonBase = string(base)
		}
	}
	var saved store.WeekPost
	var updated bool
	if known.ID == 0 {
		saved, updated = b.considerNewPost(ctx, post)
	} else {
		saved, updated = b.updateKnownPost(ctx, post)
	}
	if !updated || waiting {
		return
	}
	if saved.ID == unclosed.ID {
		if _, err := b.showUnclosedWeek(ctx, saved, true); err != nil {
			slog.Warn("update unclosed week", "error", err)
		}
		return
	}
	b.onPostChanged(ctx, saved, msg)
}

// updateKnownPost сохраняет правку поста текущей недели
func (b *Service) updateKnownPost(ctx context.Context, post store.WeekPost) (store.WeekPost, bool) {
	saved, updated, err := b.store.SaveWeekPost(ctx, post)
	if err != nil {
		slog.Error("save week post", "error", err)
		b.chat.Notify(ctx, "⚠️ Правка поста недели не сохранена, подробности в логах бота")
	}
	return saved, updated
}

func (b *Service) isCurrentWeek(post store.WeekPost) bool {
	return sameDay(b.postWeek(post), calendar.WeekStart(b.now()))
}

func (b *Service) postWeek(post store.WeekPost) time.Time {
	if post.WeekStart.IsZero() {
		return calendar.WeekStart(post.PostedAt.In(b.now().Location()))
	}
	year, month, day := post.WeekStart.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, b.now().Location())
}

// considerNewPost принимает новое сообщение как пост недели, если оно подходит; true - принято
func (b *Service) considerNewPost(ctx context.Context, post store.WeekPost) (store.WeekPost, bool) {
	now := b.now()
	date := parser.FirstPostDate(post.Text, now)
	if date.IsZero() {
		return store.WeekPost{}, false
	}
	week := calendar.WeekStart(now)
	post.WeekStart = calendar.WeekStart(date)
	if !post.WeekStart.Equal(week) {
		return store.WeekPost{}, false
	}
	current, err := b.store.LatestWeekPost(ctx, b.userID)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		slog.Error("load week post", "error", err)
		return store.WeekPost{}, false
	default:
		if !b.postWeek(post).After(b.postWeek(current)) {
			return store.WeekPost{}, false
		}
	}
	if _, err := b.store.WeekPostForWeek(ctx, b.userID, post.WeekStart); !errors.Is(err, store.ErrNotFound) {
		if err != nil {
			slog.Error("find post for week", "error", err)
		}
		return store.WeekPost{}, false
	}
	saved, _, err := b.store.SaveWeekPost(ctx, post)
	if err != nil {
		slog.Error("save week post", "error", err)
		b.chat.Notify(ctx, "⚠️ Пост недели не сохранён, подробности в логах бота")
		return store.WeekPost{}, false
	}
	return saved, true
}

// onPostChanged обновляет текущий предпросмотр и сообщает о новых проблемах, вызывать под postMu
func (b *Service) onPostChanged(ctx context.Context, post store.WeekPost, msg *models.Message) {
	w, err := b.loadWeekOf(ctx, post)
	next := store.ActiveWeekView{PostID: post.ID, WeekStart: calendar.WeekStart(b.now())}
	if err == nil {
		b.removeResolvedDailyReminders(ctx, w.report, next.WeekStart)
	}
	active := b.active
	if sameDay(active.WeekStart, next.WeekStart) {
		next.Submit, next.Header = active.Submit, active.Header
	}
	v := b.viewOf(ctx, w, err, next.Submit, next.Header)
	b.syncWeekArchive(ctx, post, v, msg)
	if !v.live {
		return
	}
	event := postChanged
	if err != nil {
		event = postInvalid
	}
	next.Problems = v.problems
	if err := b.showActive(ctx, event, v, next); err != nil {
		slog.Warn("update active preview", "error", err)
	}
}

// RefreshAfterSubmit перерисовывает текущий предпросмотр после отправки в Jira
func (b *Service) RefreshAfterSubmit(ctx context.Context, post store.WeekPost) {
	b.postMu.Lock()
	defer b.postMu.Unlock()
	current, err := b.store.WeekPostByMessage(ctx, post.ChatID, post.MessageID)
	if err != nil {
		slog.Warn("read post after submit", "error", err)
		return
	}
	if !b.isCurrentWeek(current) && current.ArchiveText == "" {
		if _, err := b.showUnclosedWeek(ctx, current, true); err != nil {
			slog.Warn("refresh unclosed week after submit", "error", err)
		}
		return
	}
	if b.active.PostID == post.ID && b.isCurrentWeek(current) {
		b.onPostChanged(ctx, current, nil)
		return
	}
	w, err := b.loadWeekOf(ctx, current)
	b.syncWeekArchive(ctx, current, b.viewOf(ctx, w, err, false, ""), nil)
}
