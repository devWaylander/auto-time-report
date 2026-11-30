package week

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/bot/miniapp"
	"github.com/devWaylander/auto-time-report/internal/bot/week/card"
	"github.com/devWaylander/auto-time-report/internal/calendar"
	"github.com/devWaylander/auto-time-report/internal/parser"
	"github.com/devWaylander/auto-time-report/internal/store"
)

const (
	submitPrefix = "s:"
	// "Обновить" под уведомлением о посте из прошлых версий бота: n:<ID поста>
	noticePrefix = "n:"
	hideData     = "x"
	// Превью по кнопке: viewStatus и viewSubmit перерисовывают это же сообщение, viewNew присылает новое
	viewStatus = "v:status"
	viewSubmit = "v:submit"
	viewNew    = "v:new"
)

// weekState - пост недели вместе с тем, что из него уже записано в Jira
type weekState struct {
	post   store.WeekPost
	report parser.Report
	// Уже записанные worklog'и по ключу "задача|дата"
	submitted map[string]store.Submission
	// Периоды с записанными worklog'ами, ещё не отправленные на проверку
	unapproved []int64
	// Недели с подтверждённой отправкой периода на проверку
	requestedWeeks map[string]bool
}

func submissionKey(issue string, date time.Time) string {
	return issue + "|" + date.Format("2006-01-02")
}

// pendingWorklogs - worklog'и из поста, которых ещё нет в Jira
func (w weekState) pendingWorklogs() []parser.Worklog {
	var out []parser.Worklog
	for _, wl := range w.report.Worklogs {
		if _, ok := w.submitted[submissionKey(wl.IssueKey, wl.Date)]; !ok {
			out = append(out, wl)
		}
	}
	return out
}

// worklog - запись поста по задаче и дню
func (w weekState) worklog(issue string, date time.Time) (parser.Worklog, bool) {
	for _, wl := range w.report.Worklogs {
		if wl.IssueKey == issue && sameDay(wl.Date, date) {
			return wl, true
		}
	}
	return parser.Worklog{}, false
}

var errNoPost = errors.New("no week post")

const noWeekPostText = "📝 Поста текущей недели в канале пока нет"
const emptyWeekPostText = "Пост недели найден, записей пока нет"

func (b *Service) currentWeekPost(ctx context.Context) (store.WeekPost, error) {
	return b.store.WeekPostForWeek(ctx, b.userID, calendar.WeekStart(b.now()))
}

// workingWeekPost определяет единственный пост, для которого разрешена запись в Jira
func (b *Service) workingWeekPost(ctx context.Context) (store.WeekPost, error) {
	post, err := b.unclosedWeek(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return b.currentWeekPost(ctx)
	}
	return post, err
}

// loadWeek читает рабочий пост и сверяет его с уже записанным
func (b *Service) loadWeek(ctx context.Context) (weekState, error) {
	post, err := b.workingWeekPost(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return weekState{}, errNoPost
	}
	if err != nil {
		return weekState{}, err
	}
	return b.loadWeekOf(ctx, post)
}

// loadWeekOf - то же для конкретного поста
func (b *Service) loadWeekOf(ctx context.Context, post store.WeekPost) (weekState, error) {
	reference := b.now()
	if !b.isCurrentWeek(post) {
		reference = b.postWeek(post).AddDate(0, 0, 6)
	}
	report, err := parser.Parse(post.Text, b.cfg.DefaultIssue, reference)
	if err != nil {
		return weekState{post: post}, err
	}

	// Целые недели, как в превью: записанный в Jira день мог пропасть из поста
	dates := report.Dates()
	subs, err := b.store.SubmissionsBetween(ctx, b.userID, calendar.WeekStart(dates[0]), calendar.WeekStart(dates[len(dates)-1]).AddDate(0, 0, 6))
	if err != nil {
		return weekState{}, err
	}
	w := weekState{post: post, report: report, submitted: map[string]store.Submission{}, requestedWeeks: map[string]bool{}}
	checkedPeriods := map[int64]bool{}
	for _, s := range subs {
		w.submitted[submissionKey(s.IssueKey, s.WorkDate)] = s
		// У найденных в Jira записей периода нет: на проверку их отправляют вместе с остальными днями
		if s.Manual {
			continue
		}
		requested, checked := checkedPeriods[s.PeriodID]
		if !checked {
			requested, err = b.store.PeriodRequested(ctx, b.userID, s.PeriodID)
			if err != nil {
				return weekState{}, err
			}
			checkedPeriods[s.PeriodID] = requested
			if !requested {
				w.unapproved = append(w.unapproved, s.PeriodID)
			}
		}
		if requested {
			w.requestedWeeks[calendar.WeekStart(s.WorkDate).Format(time.DateOnly)] = true
		}
	}
	return w, nil
}

// SendPreview присылает превью недели и сообщает, удалось ли его показать
func (b *Service) SendPreview(ctx context.Context, submit bool) bool {
	if err := b.showPreview(ctx, submit, ""); err != nil {
		slog.Error("send preview", "error", err)
		return false
	}
	return true
}

// weekView - сообщение о посте: превью с предупреждениями под ним или ошибки разбора
type weekView struct {
	text         string
	markup       models.ReplyMarkup
	problems     string // ошибки разбора или предупреждения; пусто - с постом всё в порядке
	live         bool   // сообщение про конкретный пост: его можно держать живым
	archiveText  string // итог недели без отметки "сегодня"
	archiveKnown bool   // расчёт достоверен, пустой итог означает незавершённую неделю
}

// viewOf собирает сообщение по результату loadWeek; header - строка над ним
func (b *Service) viewOf(ctx context.Context, w weekState, err error, submit bool, header string) weekView {
	// Даже без превью оставляем "Обновить": поправил пост - нажал, не набирая команду заново
	keys := previewKeys{Submit: submit, PostURL: postURL(w.post.ChatID, w.post.MessageID)}
	withHeader := func(text string) string {
		if header == "" {
			return text
		}
		return header + "\n\n" + text
	}
	switch {
	case errors.Is(err, errNoPost):
		keys.ChannelURL = b.weekChannelURL(ctx)
		return weekView{text: noWeekPostText, markup: previewKeyboard(keys)}
	case errors.Is(err, parser.ErrNoEntries):
		return weekView{text: withHeader(emptyWeekPostText), markup: previewKeyboard(keys), live: true, archiveKnown: true}
	case err != nil && w.post.ID != 0:
		problems := "⚠️ В посте недели ошибки:\n" + formatParseErrors(err)
		return weekView{text: withHeader(problems), markup: previewKeyboard(keys), problems: problems, live: true, archiveKnown: true}
	case err != nil:
		slog.Error("load week", "error", err)
		return weekView{text: "⚠️ Предпросмотр не собран, подробности в логах бота", markup: previewKeyboard(keys)}
	}

	in := b.previewInput(ctx, w)
	in.Submit = submit
	keys.PostID, keys.Hash = w.post.ID, hashText(w.post.Text)
	keys.Pending, keys.Unapproved, keys.Filled = in.Pending, in.Unapproved, !in.Unfilled
	text := in.Render()
	problems := b.warnings(ctx, w.report)
	if problems != "" {
		text += "\n\n" + problems
	}
	view := weekView{
		text: withHeader(text), markup: miniapp.Keyboard(b.cfg.MiniAppURL, previewKeyboard(keys), w.post.ID, submit, false), problems: problems, live: true,
		archiveKnown: !in.CalendarDown || in.Mismatch || in.Pending > 0,
	}
	if in.Complete() {
		in.Today = time.Time{}
		view.archiveText = in.Render()
	}
	return view
}

// warnings - предупреждения по разобранному посту: даты без записей и правки дней, уже записанных в Jira
func (b *Service) warnings(ctx context.Context, report parser.Report) string {
	var parts []string
	if warning := emptyDatesWarning(report); warning != "" {
		parts = append(parts, warning)
	}
	if warning, err := b.changedSubmitted(ctx, report); err != nil {
		slog.Error("compare with submitted", "error", err)
	} else if warning != "" {
		parts = append(parts, warning)
	}
	return strings.Join(parts, "\n\n")
}

func (b *Service) previewInput(ctx context.Context, w weekState) card.Preview {
	dates := w.report.Dates()
	from, to := calendar.WeekStart(dates[0]), calendar.WeekStart(dates[len(dates)-1]).AddDate(0, 0, 6)
	today := b.today()

	in := card.Preview{
		Today: today, Unapproved: len(w.unapproved),
		Requested: len(w.unapproved) == 0 && w.requestedWeeks[b.postWeek(w.post).Format(time.DateOnly)],
	}
	for _, date := range dates {
		if !w.requestedWeeks[calendar.WeekStart(date).Format(time.DateOnly)] {
			in.Requested = false
			break
		}
	}
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		kind, err := b.cal.Day(ctx, d)
		if err != nil {
			in.CalendarDown = true
		}
		line := card.Day{Date: d, Kind: kind, Vacation: kind != calendar.Off && b.onVacation(ctx, d)}
		for _, wl := range w.report.Worklogs {
			if !sameDay(wl.Date, d) {
				continue
			}
			line.Total += wl.Duration()
			line.Worklogs++
			line.Issues = append(line.Issues, wl.IssueKey+" "+parser.FormatDuration(wl.Duration()))
			if s, ok := w.submitted[submissionKey(wl.IssueKey, wl.Date)]; ok {
				line.Submitted++
				if s.Manual {
					line.Manual++
				}
			}
		}
		if len(line.Issues) < 2 {
			line.Issues = nil
		}
		for _, s := range w.submitted {
			if !sameDay(s.WorkDate, d) {
				continue
			}
			line.InJira += s.Duration
			if wl, ok := w.worklog(s.IssueKey, d); !ok || wl.Duration() != s.Duration {
				line.Mismatch = true
			}
		}
		in.Mismatch = in.Mismatch || line.Mismatch

		in.Norm += kind.Norm()
		in.Total += line.Total
		if kind != calendar.Off && line.Total == 0 && !line.Vacation {
			in.Unfilled = true
			if !d.After(today) {
				in.Missing = append(in.Missing, d)
			}
		}
		if kind != calendar.Off || line.Total > 0 || line.InJira > 0 {
			in.Days = append(in.Days, line)
		}
	}
	in.Pending = len(w.pendingWorklogs())
	return in
}

// onVacation - день в отпуске из /vacation. Ошибка базы не мешает превью: день считается рабочим
func (b *Service) onVacation(ctx context.Context, d time.Time) bool {
	ok, err := b.store.OnVacation(ctx, b.userID, d)
	if err != nil {
		slog.Error("check vacation", "error", err)
	}
	return ok
}

// previewKeys - из чего собираются кнопки под превью
type previewKeys struct {
	Submit     bool // режим отправки
	PostID     int64
	Hash       string
	PostURL    string // кнопка "Пост"; пусто - без неё
	ChannelURL string // кнопка "В канал", когда ещё нет поста текущей недели
	Pending    int
	Unapproved int
	Filled     bool // все рабочие дни заполнены: можно на проверку
}

// previewKeyboard - кнопки под превью. Сверху действие: в режиме отправки - запись, если есть что
// записывать, в режиме статуса - переход к отправке. На проверку - только когда заполнены все рабочие дни.
// Снизу "Обновить" и ссылка на пост или канал
func previewKeyboard(k previewKeys) models.InlineKeyboardMarkup {
	refresh := models.InlineKeyboardButton{Text: "🔄 Обновить", CallbackData: viewStatus}
	if k.Submit {
		refresh.CallbackData = viewSubmit
	}
	nav := append([]models.InlineKeyboardButton{refresh}, postButton(k.PostURL)...)
	if k.ChannelURL != "" {
		nav = append(nav, models.InlineKeyboardButton{Text: "🔗 В канал", URL: k.ChannelURL})
	}

	var row []models.InlineKeyboardButton
	if !k.Submit {
		if k.Pending > 0 || k.Unapproved > 0 && k.Filled {
			row = append(row, models.InlineKeyboardButton{Text: "📨 К отправке", CallbackData: viewSubmit})
		}
	} else {
		nav = append(nav, models.InlineKeyboardButton{Text: "✖️ Скрыть", CallbackData: hideData})
		data := func(approve bool) string {
			a := "0"
			if approve {
				a = "1"
			}
			return fmt.Sprintf("%s%d:%s:%s", submitPrefix, k.PostID, k.Hash, a)
		}
		switch {
		case k.Pending > 0:
			row = append(row, models.InlineKeyboardButton{Text: "✍️ Записать", CallbackData: data(false)})
			if k.Filled {
				row = append(row, models.InlineKeyboardButton{Text: "📨 Записать и на проверку", CallbackData: data(true)})
			}
		case k.Unapproved > 0 && k.Filled:
			row = append(row, models.InlineKeyboardButton{Text: "📨 Отправить на проверку", CallbackData: data(true)})
		}
	}
	if len(row) == 0 {
		return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{nav}}
	}
	return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row, nav}}
}

// postButton - кнопка-ссылка на пост недели; без ссылки кнопки нет
func postButton(url string) []models.InlineKeyboardButton {
	if url == "" {
		return nil
	}
	return []models.InlineKeyboardButton{{Text: "🔗 Пост", URL: url}}
}

// StatusKeyboard - "Статус" под напоминаниями и итогом отправки: присылает свежее превью отдельным
// сообщением. Рядом "Пост", если передана ссылка
func StatusKeyboard(postURL string) models.InlineKeyboardMarkup {
	row := append([]models.InlineKeyboardButton{{Text: "📊 Статус", CallbackData: viewNew}}, postButton(postURL)...)
	return models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}
}

// postURL - ссылка на сообщение канала. Вид t.me/c/... работает и для закрытых каналов, если читатель
// в них состоит. У каналов ID начинается с -100, у остальных чатов таких ссылок нет
func postURL(chatID, messageID int64) string {
	id, ok := strings.CutPrefix(strconv.FormatInt(chatID, 10), "-100")
	if !ok || id == "" || messageID <= 0 {
		return ""
	}
	return fmt.Sprintf("https://t.me/c/%s/%d", id, messageID)
}

// weekChannelURL открывает последний пост или сам канал, если бот ещё не видел постов
func (b *Service) weekChannelURL(ctx context.Context) string {
	post, err := b.store.LatestWeekPostInChannel(ctx, b.userID, b.cfg.ChannelID)
	if err == nil {
		if link := postURL(post.ChatID, post.MessageID); link != "" {
			return link
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		slog.Warn("load last post for channel link", "error", err)
	}

	chat, err := b.chat.API.GetChat(ctx, &tgbot.GetChatParams{ChatID: b.cfg.ChannelID})
	if err != nil {
		slog.Warn("load channel link", "error", b.chat.Redact(err.Error()))
		return ""
	}
	if chat == nil {
		return ""
	}
	if chat.Username != "" {
		return "https://t.me/" + chat.Username
	}
	if chat.PinnedMessage != nil {
		if link := postURL(chat.ID, int64(chat.PinnedMessage.ID)); link != "" {
			return link
		}
	}
	return chat.InviteLink
}

// hashText - короткий отпечаток текста поста: кнопка превью сработает, только если пост с тех пор не менялся
func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:5])
}

func (b *Service) PreviewText(ctx context.Context, postID int64, archive, submit bool) (string, error) {
	if archive {
		week, err := b.store.WeekArchive(ctx, b.userID, b.cfg.ChannelID, postID)
		return card.FormatArchive(week.Text), err
	}
	post, err := b.workingWeekPost(ctx)
	if err != nil {
		return "", err
	}
	if post.ID != postID {
		return "", store.ErrNotFound
	}
	week, err := b.loadWeekOf(ctx, post)
	view := b.viewOf(ctx, week, err, submit, "")
	return view.text, nil
}

// emptyDatesWarning - предупреждение о датах без записей. Это не ошибка: день может быть ещё не дописан
func emptyDatesWarning(report parser.Report) string {
	dates := make([]string, len(report.EmptyDates))
	for i, d := range report.EmptyDates {
		dates[i] = d.Format("02.01")
	}
	switch len(dates) {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("⚠️ %s: дата есть, записей под ней нет", dates[0])
	default:
		return fmt.Sprintf("⚠️ %s: даты есть, записей под ними нет", strings.Join(dates, ", "))
	}
}

// changedSubmitted предупреждает о правках в днях, которые уже записаны в Jira: бот их не перезаписывает
func (b *Service) changedSubmitted(ctx context.Context, report parser.Report) (string, error) {
	// Берём целые недели: удалённый крайний день тоже должен попасть в проверку
	dates := report.Dates()
	from, to := calendar.WeekStart(dates[0]), calendar.WeekStart(dates[len(dates)-1]).AddDate(0, 0, 6)
	subs, err := b.store.SubmissionsBetween(ctx, b.userID, from, to)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, s := range subs {
		var found *parser.Worklog
		for i, w := range report.Worklogs {
			if w.IssueKey == s.IssueKey && sameDay(w.Date, s.WorkDate) {
				found = &report.Worklogs[i]
				break
			}
		}
		where := "в Jira"
		if s.Manual {
			where = "в Jira вручную"
		}
		switch {
		case found == nil:
			lines = append(lines, fmt.Sprintf("• %s %s: %s %s, а из поста запись пропала",
				s.WorkDate.Format("02.01"), s.IssueKey, where, parser.FormatDuration(s.Duration)))
		case found.Duration() != s.Duration:
			lines = append(lines, fmt.Sprintf("• %s %s: %s %s, в посте теперь %s",
				s.WorkDate.Format("02.01"), s.IssueKey, where, parser.FormatDuration(s.Duration), parser.FormatDuration(found.Duration())))
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return "⚠️ Изменены дни, уже записанные в Jira. Бот их не перезаписывает, правка вручную в календаре WorklogPRO:\n" +
		strings.Join(lines, "\n"), nil
}

// Сколько ошибок разбора показывать: сообщение Telegram ограничено 4096 символами
const maxShownErrors = 25

func formatParseErrors(err error) string {
	all := strings.Split(err.Error(), "\n")
	var lines []string
	for i, line := range all {
		if i == maxShownErrors {
			lines = append(lines, fmt.Sprintf("… и ещё %d", len(all)-maxShownErrors))
			break
		}
		lines = append(lines, "• "+html.EscapeString(line))
	}
	return strings.Join(lines, "\n")
}

func sameDay(a, b time.Time) bool {
	return a.Format("2006-01-02") == b.Format("2006-01-02")
}
