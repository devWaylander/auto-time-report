package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/jira"
	"github.com/devWaylander/auto-time-report/internal/store"
)

func TestRefusal(t *testing.T) {
	b := &Bot{clock: fixedClock}
	if r := b.refusalLocked(); r != "" {
		t.Fatalf("unexpected refusal: %s", r)
	}
	for range maxAttemptsPerHour {
		b.attempts = append(b.attempts, b.clock())
	}
	if b.refusalLocked() == "" {
		t.Fatal("no refusal after too many attempts")
	}
	b.attempts = []time.Time{b.clock().Add(-2 * time.Hour)}
	if r := b.refusalLocked(); r != "" || len(b.attempts) != 0 {
		t.Fatalf("old attempts not pruned: %q %v", r, b.attempts)
	}
	b.locked = true
	if !strings.Contains(b.refusalLocked(), "/unlock") {
		t.Fatal("no refusal while locked")
	}
}

func TestPassphraseStartingWithSlash(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()

	post := channelPost("19.10\nРабота - 8ч\n\n20.10\nРабота - 8ч", day(10, 19))
	deliverPost(ctx, b, post, false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}

	msg := replyDM("/Str0ng-Passphrase-XYZ", 7)
	b.onMessage(ctx, msg)

	if runner.passphrase != "/Str0ng-Passphrase-XYZ" {
		t.Fatalf("runner got passphrase %q", runner.passphrase)
	}
	calls := tg.take()
	deleted := map[string]bool{}
	for _, c := range calls {
		if c.method == "deleteMessage" {
			deleted[c.params["message_id"]] = true
		}
	}
	if !deleted[fmt.Sprint(msg.ID)] || !deleted["7"] {
		t.Fatalf("passphrase or prompt not deleted: %v", deleted)
	}
	if !strings.Contains(lastParam(calls, "sendMessage", "reply_markup"), "v:new") {
		t.Error("outcome has no status button")
	}
	for _, text := range tg.sent(calls) {
		if strings.Contains(text, "Str0ng") {
			t.Fatalf("passphrase echoed back: %q", text)
		}
	}
	subs, err := st.SubmissionsBetween(ctx, b.userID, day(10, 19), day(10, 25))
	if err != nil || len(subs) != 2 {
		t.Fatalf("submissions = %+v, %v; want 2", subs, err)
	}
	if b.pending != nil || b.running {
		t.Fatal("state not reset after submit")
	}
}

func TestExpiredPassphraseIsDeletedNotUsed(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	b.pending = &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(-time.Second)}

	b.onMessage(context.Background(), replyDM("late passphrase", 7))
	if runner.passphrase != "" {
		t.Fatal("expired passphrase was used")
	}
	if countMethod(tg.take(), "deleteMessage") != 2 {
		t.Fatal("expired passphrase or prompt not deleted")
	}
}

// Запрос фразы не висит дольше срока: по таймеру он удаляется, а сообщение после этого фразой не считается
func TestPendingExpiresByTimer(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	p := &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.pending = p

	// Таймер от прежнего нажатия не трогает новое ожидание
	b.expirePending(&pendingSubmit{promptID: 6})
	if b.pending != p || len(tg.take()) != 0 {
		t.Fatal("stale timer touched the current prompt")
	}

	b.expirePending(p)
	calls := tg.take()
	if b.pending != nil || lastParam(calls, "deleteMessage", "message_id") != "7" {
		t.Fatalf("prompt not expired: %+v", calls)
	}
	if texts := tg.sent(calls); len(texts) != 1 || !strings.Contains(texts[0], "истекло") {
		t.Fatalf("expected expiry notice, got %q", texts)
	}
	b.onMessage(context.Background(), dm("late passphrase"))
	if runner.passphrase != "" {
		t.Fatal("message after expiry was used as passphrase")
	}
	tg.take()
}

// Повторное нажатие отправки заменяет запрос фразы: прежний удаляется
func TestSecondSubmitReplacesPrompt(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч", day(10, 19)), false)
	b.onMessage(ctx, dm("/submit"))
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	tg.take()

	pressButton(ctx, b, activeView(t, b).MessageID, fmt.Sprintf("s:%d:%s:0", saved.ID, hashText(saved.Text)))
	calls := tg.take()
	if lastParam(calls, "deleteMessage", "message_id") != "7" || b.pending == nil || b.pending.promptID == 7 {
		t.Fatalf("old prompt not replaced: %+v", calls)
	}
	latest := b.pending
	oldReply := replyDM("ответ на прежний запрос", 7)
	b.onMessage(ctx, oldReply)
	if calls := tg.take(); lastParam(calls, "deleteMessage", "message_id") != fmt.Sprint(oldReply.ID) || b.pending != latest || len(runner.jobs) != 0 {
		t.Fatalf("old reply was accepted or left in the chat: %+v", calls)
	}
	b.onMessage(ctx, dm("/status"))
	if calls := tg.take(); lastParam(calls, "sendRichMessage", "text") == "" || b.pending != latest || len(runner.jobs) != 0 {
		t.Fatalf("status request interfered with passphrase prompt: %+v", calls)
	}
	b.pending = nil
}

func TestSubmitPromptKeepsPreviewKeyboard(t *testing.T) {
	b, tg, _, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч", day(10, 19)), false)
	b.onMessage(ctx, dm("/submit"))
	post, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf("s:%d:%s:0", post.ID, hashText(post.Text))
	if calls := tg.take(); !strings.Contains(lastParam(calls, "sendRichMessage", "reply_markup"), data) {
		t.Fatalf("submit preview did not offer the action: %+v", calls)
	}
	press := func() []apiCall {
		t.Helper()
		pressButton(ctx, b, activeView(t, b).MessageID, data)
		calls := tg.take()
		if countMethod(calls, "editMessageReplyMarkup") != 0 {
			t.Fatalf("submit preview lost its keyboard: %+v", calls)
		}
		return calls
	}
	tg.mu.Lock()
	tg.sendsFail = true
	tg.mu.Unlock()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending != nil {
		t.Fatalf("failed prompt started passphrase handling: %+v", calls)
	}
	tg.mu.Lock()
	tg.sendsFail = false
	tg.mu.Unlock()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after failed prompt: %+v", calls)
	}
	b.onMessage(ctx, dm("/cancel"))
	tg.take()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after cancellation: %+v", calls)
	}
	b.expirePending(b.pending)
	tg.take()
	if calls := press(); countMethod(calls, "sendMessage") != 1 || b.pending == nil {
		t.Fatalf("could not retry after expiry: %+v", calls)
	}
	b.pending = nil
}

func TestCancelWhilePending(t *testing.T) {
	b, tg, runner, _ := newTelegramBot(t)
	b.pending = &pendingSubmit{postID: 1, hash: "x", promptID: 7, expires: fixedClock().Add(time.Minute)}

	b.onMessage(context.Background(), replyDM("/cancel", 7))
	if b.pending != nil || runner.passphrase != "" {
		t.Fatal("/cancel did not cancel or was taken as passphrase")
	}
	tg.take()
}

// День, поставленный в Jira руками, бот запоминает: превью считает его записанным, а расхождение с постом
// видно в итоге отправки
func TestWorklogFoundInJiraIsRemembered(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	runner.inJira = map[string]time.Duration{"2026-10-19": 6 * time.Hour}

	deliverPost(ctx, b, channelPost("19.10\nРабота - 8ч\n\n20.10\nРабота - 8ч", day(10, 19)), false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	tg.take()

	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.onMessage(ctx, replyDM("Str0ng-Passphrase-XYZ", 7))
	outcome := strings.Join(tg.sent(tg.take()), "\n")
	if !strings.Contains(outcome, "уже было в Jira вручную, пропущено. ⚠️ В Jira 6ч, в посте 8ч") {
		t.Fatalf("outcome does not show the mismatch:\n%s", outcome)
	}

	subs, err := st.SubmissionsBetween(ctx, b.userID, day(10, 19), day(10, 25))
	if err != nil || len(subs) != 2 || !subs[0].Manual || subs[0].Duration != 6*time.Hour || subs[1].Manual {
		t.Fatalf("submissions = %+v, %v", subs, err)
	}

	b.onMessage(ctx, dm("/status"))
	preview := strings.Join(tg.sent(tg.take()), "\n")
	if strings.Contains(preview, "К записи в Jira") || !strings.Contains(preview, "<tr><td><code>Пн&#160;19.10&#160;· 8ч&#160;&#160;</code>⚠️ вручную · в Jira 6ч</td></tr>") {
		t.Fatalf("manual day is not counted as written or its mismatch is hidden:\n%s", preview)
	}

	// Правка поста по такому дню - то же предупреждение, что и для записей бота
	deliverPost(ctx, b, edit(&models.Message{ID: int(saved.MessageID), Chat: models.Chat{ID: saved.ChatID}},
		"19.10\nРабота - 7ч\n\n20.10\nРабота - 8ч", day(10, 21)), true)
	if warn := strings.Join(tg.sent(tg.take()), "\n"); !strings.Contains(warn, "в Jira вручную 6ч, в посте теперь 7ч") {
		t.Fatalf("no warning for the manual day:\n%s", warn)
	}
}

// Часть дня уже в Jira: в отправку уходит только недостающий worklog, записанный не трогается
func TestSubmitOnlyMissingWorklogOfPartialDay(t *testing.T) {
	b, tg, runner, st := newTelegramBot(t)
	ctx := context.Background()
	deliverPost(ctx, b, channelPost("20.10\nРабота - 6ч\n\nXYZ-101\n20.10\nСозвон - 2ч", day(10, 20)), false)
	saved, err := st.LatestWeekPost(ctx, b.userID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveSubmission(ctx, store.Submission{
		UserID: b.userID, WeekPostID: saved.ID, IssueKey: "ABC-1", WorkDate: day(10, 20),
		Duration: 6 * time.Hour, Comment: "Работа - 6ч", WorklogID: 1, PeriodID: 228,
	}); err != nil {
		t.Fatal(err)
	}
	b.onMessage(ctx, dm("/submit"))
	tg.take()
	live := liveID(t, b)

	b.pending = &pendingSubmit{postID: saved.ID, hash: hashText(saved.Text), promptID: 7, expires: fixedClock().Add(time.Minute)}
	b.onMessage(ctx, replyDM("Str0ng-Passphrase-XYZ", 7))
	calls := tg.take()
	// После отправки живой предпросмотр показывает свежее состояние на месте
	const writtenTuesday = "<tr><td><code>Вт&#160;20.10&#160;· 8ч&#160;&#160;</code>☑️</td></tr>"
	if lastParam(calls, "editMessageText", "message_id") != live || !strings.Contains(lastParam(calls, "editMessageText", "text"), writtenTuesday) {
		t.Fatalf("live preview not refreshed after submit: %+v", calls)
	}
	if len(runner.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(runner.jobs))
	}
	got := runner.jobs[0].Worklogs
	if len(got) != 1 || got[0].IssueKey != "XYZ-101" || got[0].Duration != 2*time.Hour || !got[0].Date.Equal(day(10, 20)) {
		t.Fatalf("job worklogs = %+v, want only XYZ-101 20.10 2ч", got)
	}

	b.onMessage(ctx, dm("/status"))
	if preview := strings.Join(tg.sent(tg.take()), "\n"); !strings.Contains(preview, writtenTuesday) || strings.Contains(preview, "К записи") {
		t.Fatalf("day is not fully written after submit:\n%s", preview)
	}
}

func TestDescribeError(t *testing.T) {
	if got := describeError(corp.ErrBadPassphrase); !strings.Contains(got, "не подошла") {
		t.Errorf("bad passphrase: %s", got)
	}
	auth := fmt.Errorf("check: %w", jira.ErrAuth)
	if !isAuthError(auth) || !strings.Contains(describeError(auth), "/unlock") {
		t.Errorf("auth error: %s", describeError(auth))
	}
	if !isAuthError(corp.ErrVPNAuth) {
		t.Error("vpn auth error is not recognized")
	}
	if got := describeError(errors.New("<script>")); strings.Contains(got, "<script>") {
		t.Errorf("error text is not escaped: %s", got)
	}
}

func TestRenderOutcome(t *testing.T) {
	o := corp.Outcome{
		Worklogs: []corp.WorklogResult{
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 19), Duration: 8 * time.Hour}, Status: corp.StatusCreated},
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 20), Duration: 8 * time.Hour}, Status: corp.StatusFailed},
			{Job: corp.WorklogJob{IssueKey: "ABC-1", Date: day(10, 21), Duration: 8 * time.Hour}, Status: corp.StatusSkipped},
		},
		Approved:    []int64{228},
		CalendarURL: "https://jira.example.com/secure/WorklogPROWorklogCalendar!default.jspa",
	}
	text := renderOutcome(o, errors.New("boom"))
	for _, want := range []string{"Остановлено", "19.10 ABC-1 8ч - записано", "20.10 ABC-1 8ч - ошибка", "21.10 ABC-1 8ч - очередь не дошла", "Период 228"} {
		if !strings.Contains(text, want) {
			t.Errorf("outcome has no %q:\n%s", want, text)
		}
	}
}
