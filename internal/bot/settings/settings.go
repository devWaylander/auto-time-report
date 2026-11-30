// Package settings обрабатывает настройки напоминаний и отпуска
package settings

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/chat"
	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/store"
)

type Handler struct {
	store  *store.Store
	userID int64
	chat   *chat.Client
	now    func() time.Time
}

func New(st *store.Store, userID int64, client *chat.Client, now func() time.Time) *Handler {
	return &Handler{store: st, userID: userID, chat: client, now: now}
}

func (b *Handler) HandleCommand(ctx context.Context, cmd, args string, commandID int) bool {
	switch cmd {
	case "/settings":
		b.sendSettings(ctx, commandID)
	case "/daily":
		b.cmdDaily(ctx, args)
	case "/deadline":
		b.cmdDeadline(ctx, args)
	case "/weekly":
		b.cmdWeekly(ctx, args)
	case "/vacation":
		b.cmdVacation(ctx, args)
	default:
		return false
	}
	return true
}

func (b *Handler) today() time.Time {
	now := b.now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

const settingsPrefix = "set:"

const (
	setDailyOn     = settingsPrefix + "daily:on"
	setDailyOff    = settingsPrefix + "daily:off"
	setWeeklyOn    = settingsPrefix + "weekly:on"
	setWeeklyOff   = settingsPrefix + "weekly:off"
	setDeadlineOn  = settingsPrefix + "deadline:on"
	setDeadlineOff = settingsPrefix + "deadline:off"
	setPause1      = settingsPrefix + "p1"
	setPause7      = settingsPrefix + "p7"
	setUnpause     = settingsPrefix + "p0"
)

var hhmmRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

var weekdayNames = map[string]time.Weekday{
	"пн": time.Monday, "вт": time.Tuesday, "ср": time.Wednesday, "чт": time.Thursday,
	"пт": time.Friday, "сб": time.Saturday, "вс": time.Sunday,
}

func (b *Handler) sendSettings(ctx context.Context, commandID int) {
	text, markup, err := b.settingsView(ctx, commandID)
	if err != nil {
		slog.Error("settings", "error", err)
		b.chat.Notify(ctx, "⚠️ Ошибка чтения настроек, подробности в логах бота")
		return
	}
	if _, err := b.chat.Send(ctx, text, markup); err != nil {
		slog.Error("send settings", "error", err)
	}
}

func (b *Handler) settingsView(ctx context.Context, commandID int) (string, models.ReplyMarkup, error) {
	st, err := b.store.Settings(ctx, b.userID)
	if err != nil {
		return "", nil, err
	}
	vacations, err := b.store.UpcomingVacations(ctx, b.userID, b.today())
	if err != nil {
		return "", nil, err
	}
	return renderSettings(st, vacations, b.now()), settingsKeyboard(st, b.now(), commandID), nil
}

func renderSettings(st store.Settings, vacations []store.Vacation, now time.Time) string {
	onOff := func(v bool) string {
		if v {
			return "вкл"
		}
		return "выкл"
	}
	var b strings.Builder
	b.WriteString("<b>Напоминания</b>\n\n")
	fmt.Fprintf(&b, "🔔 Ежедневное: %s · %s\n", onOff(st.DailyEnabled), st.DailyTime)
	fmt.Fprintf(&b, "📅 Недельный предпросмотр: %s · %s %s\n", onOff(st.WeeklyEnabled),
		strings.ToLower(calendar.ShortWeekday(st.WeeklyWeekday)), st.WeeklyTime)
	fmt.Fprintf(&b, "⏰ Заполнение таймшита к середине и концу месяца: %s · %s\n", onOff(st.DeadlineEnabled), st.DeadlineTime)
	if now.Before(st.PausedUntil) {
		fmt.Fprintf(&b, "🔕 Пауза до %s\n", st.PausedUntil.In(now.Location()).Format("02.01 15:04"))
	} else {
		b.WriteString("🔕 Паузы нет\n")
	}
	if len(vacations) == 0 {
		b.WriteString("🏖 Отпусков нет\n")
	}
	for _, v := range vacations {
		fmt.Fprintf(&b, "🏖 Отпуск %s-%s\n", v.Start.Format("02.01"), v.End.Format("02.01.2006"))
	}
	b.WriteString("\nВыходные и праздники по производственному календарю пропускаются сами\n" +
		"Время:\n" +
		"/daily 19:30, /weekly пт 16:00\n" +
		"/deadline 14:00\n\n" +
		"Отпуск: /vacation 27.10-31.10, /vacation off")
	return b.String()
}

func settingsKeyboard(st store.Settings, now time.Time, commandID int) models.ReplyMarkup {
	reminderButton := func(name string, enabled bool, on, off string) models.InlineKeyboardButton {
		if enabled {
			return models.InlineKeyboardButton{Text: "Выключить " + name, CallbackData: off}
		}
		return models.InlineKeyboardButton{Text: "Включить " + name, CallbackData: on}
	}
	pause := []models.InlineKeyboardButton{
		{Text: "Пауза до завтра", CallbackData: setPause1},
		{Text: "Пауза на неделю", CallbackData: setPause7},
	}
	if now.Before(st.PausedUntil) {
		pause = []models.InlineKeyboardButton{{Text: "Снять паузу", CallbackData: setUnpause}}
	}
	return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{
		{reminderButton("ежедневное", st.DailyEnabled, setDailyOn, setDailyOff)},
		{reminderButton("недельное", st.WeeklyEnabled, setWeeklyOn, setWeeklyOff)},
		{reminderButton("напоминание о таймшите", st.DeadlineEnabled, setDeadlineOn, setDeadlineOff)},
		pause,
		{chat.HideCommandButton(commandID)},
	}}
}

func (b *Handler) HandleCallback(ctx context.Context, cq *models.CallbackQuery, messageID int) bool {
	if !strings.HasPrefix(cq.Data, settingsPrefix) {
		return false
	}
	var change func(*store.Settings)
	switch cq.Data {
	case setDailyOn, setDailyOff:
		change = func(st *store.Settings) { st.DailyEnabled = cq.Data == setDailyOn }
	case setWeeklyOn, setWeeklyOff:
		change = func(st *store.Settings) { st.WeeklyEnabled = cq.Data == setWeeklyOn }
	case setDeadlineOn, setDeadlineOff:
		change = func(st *store.Settings) { st.DeadlineEnabled = cq.Data == setDeadlineOn }
	case setPause1:
		change = func(st *store.Settings) { st.PausedUntil = b.today().AddDate(0, 0, 1) }
	case setPause7:
		change = func(st *store.Settings) { st.PausedUntil = b.today().AddDate(0, 0, 7) }
	case setUnpause:
		change = func(st *store.Settings) { st.PausedUntil = time.Time{} }
	}
	answer := "Кнопка устарела"
	if change != nil {
		if err := b.updateSettings(ctx, change); err != nil {
			slog.Error("update settings", "error", err)
			b.chat.Answer(ctx, cq, "Не сохранено", true)
			return true
		}
		answer = "Сохранено"
	}
	b.chat.Answer(ctx, cq, answer, false)
	if messageID == 0 {
		return true
	}

	text, markup, err := b.settingsView(ctx, chat.HiddenCommandID(cq.Message.Message))
	if err != nil {
		slog.Error("settings", "error", err)
		return true
	}
	b.chat.EditOrLog(ctx, messageID, text, markup)
	return true
}

func (b *Handler) updateSettings(ctx context.Context, change func(*store.Settings)) error {
	st, err := b.store.Settings(ctx, b.userID)
	if err != nil {
		return err
	}
	change(&st)
	return b.store.UpdateSettings(ctx, st)
}

func (b *Handler) cmdDaily(ctx context.Context, args string) {
	if !hhmmRe.MatchString(args) {
		b.chat.Notify(ctx, "Формат: /daily 19:30")
		return
	}
	if err := b.updateSettings(ctx, func(st *store.Settings) {
		st.DailyTime, st.DailyEnabled = args, true
	}); err != nil {
		slog.Error("update settings", "error", err)
		b.chat.Notify(ctx, "⚠️ Настройки не сохранены")
		return
	}
	b.chat.Notify(ctx, "🔔 Ежедневное напоминание в "+args+" по рабочим дням, если за день нет записей")
}

func (b *Handler) cmdDeadline(ctx context.Context, args string) {
	if !hhmmRe.MatchString(args) {
		b.chat.Notify(ctx, "Формат: /deadline 14:00")
		return
	}
	if err := b.updateSettings(ctx, func(st *store.Settings) {
		st.DeadlineTime, st.DeadlineEnabled = args, true
	}); err != nil {
		slog.Error("update settings", "error", err)
		b.chat.Notify(ctx, "⚠️ Настройки не сохранены")
		return
	}
	b.chat.Notify(ctx, "⏰ Напоминание о заполнении таймшита к середине и концу месяца в "+args)
}

func (b *Handler) cmdWeekly(ctx context.Context, args string) {
	day, hhmm, _ := strings.Cut(args, " ")
	weekday, ok := weekdayNames[strings.ToLower(strings.TrimSpace(day))]
	hhmm = strings.TrimSpace(hhmm)
	if !ok || !hhmmRe.MatchString(hhmm) {
		b.chat.Notify(ctx, "Формат: /weekly пт 16:00 (дни: пн вт ср чт пт сб вс)")
		return
	}
	if err := b.updateSettings(ctx, func(st *store.Settings) {
		st.WeeklyWeekday, st.WeeklyTime, st.WeeklyEnabled = weekday, hhmm, true
	}); err != nil {
		slog.Error("update settings", "error", err)
		b.chat.Notify(ctx, "⚠️ Настройки не сохранены")
		return
	}
	b.chat.Notify(ctx, fmt.Sprintf("📅 Недельный предпросмотр: %s в %s", strings.ToLower(calendar.ShortWeekday(weekday)), hhmm))
}

func (b *Handler) cmdVacation(ctx context.Context, args string) {
	today := b.today()
	if args == "off" {
		if err := b.store.CancelVacations(ctx, b.userID, today); err != nil {
			slog.Error("cancel vacations", "error", err)
			b.chat.Notify(ctx, "⚠️ Отпуск не отменён")
			return
		}
		b.chat.Notify(ctx, "🏖 Текущие и будущие отпуска отменены, напоминания снова идут")
		return
	}

	start, end, err := parseVacation(args, today)
	if err != nil {
		b.chat.Notify(ctx, "Формат: /vacation 27.10-31.10 ("+html.EscapeString(err.Error())+")")
		return
	}
	if _, err := b.store.AddVacation(ctx, b.userID, start, end); err != nil {
		slog.Error("add vacation", "error", err)
		b.chat.Notify(ctx, "⚠️ Отпуск не сохранён")
		return
	}
	b.chat.Notify(ctx, fmt.Sprintf("🏖 Отпуск %s-%s: напоминаний не будет", start.Format("02.01.2006"), end.Format("02.01.2006")))
}

// parseVacation разбирает "ДД.ММ-ДД.ММ". Год - ближайший, при котором отпуск ещё не закончился:
// в декабре "05.01-10.01" значит январь следующего года
func parseVacation(s string, today time.Time) (time.Time, time.Time, error) {
	from, to, ok := strings.Cut(strings.ReplaceAll(s, " ", ""), "-")
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("нужен диапазон")
	}
	start, err := parseDayMonth(from, today.Year(), today.Location())
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := parseDayMonth(to, today.Year(), today.Location())
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if end.Before(start) {
		end = end.AddDate(1, 0, 0)
	}
	if end.Before(today) {
		start, end = start.AddDate(1, 0, 0), end.AddDate(1, 0, 0)
	}
	if end.Sub(start) > 92*24*time.Hour {
		return time.Time{}, time.Time{}, fmt.Errorf("слишком длинный отпуск")
	}
	return start, end, nil
}

func parseDayMonth(s string, year int, loc *time.Location) (time.Time, error) {
	d, m, ok := strings.Cut(s, ".")
	day, err1 := strconv.Atoi(d)
	month, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil {
		return time.Time{}, fmt.Errorf("неизвестный формат даты %q", s)
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc)
	if t.Day() != day || int(t.Month()) != month {
		return time.Time{}, fmt.Errorf("даты %q не существует", s)
	}
	return t, nil
}
