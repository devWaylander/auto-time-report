// Package week ведёт пост недели, его карточку, напоминания и архив
package week

import (
	"context"
	"net/url"
	"sync"
	"time"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/store"
)

type Calendar interface {
	Day(context.Context, time.Time) (calendar.DayKind, error)
}

type Config struct {
	ChannelID    int64
	DefaultIssue string
	MiniAppURL   *url.URL
	WeekClosed   chan<- struct{}
}

type Service struct {
	cfg    Config
	store  *store.Store
	userID int64
	cal    Calendar
	chat   *chat.Client
	now    func() time.Time

	// Пост, активная карточка и кнопки канала меняются последовательно под postMu
	postMu    sync.Mutex
	active    store.ActiveWeekView
	botURL    string
	buttonOff bool
}

func New(cfg Config, st *store.Store, userID int64, cal Calendar, client *chat.Client, now func() time.Time) (*Service, error) {
	active, err := st.ActiveWeekView(context.Background(), userID)
	if err != nil {
		return nil, err
	}
	return &Service{cfg: cfg, store: st, userID: userID, cal: cal, chat: client, now: now, active: active}, nil
}

func (b *Service) today() time.Time {
	now := b.now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}
