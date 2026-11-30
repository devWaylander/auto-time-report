package week

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/devWaylander/auto-time-report/internal/corp"
	"github.com/devWaylander/auto-time-report/internal/store"
)

// SubmissionDialog отвечает за блокировку отправки и запрос пароль-фразы
type SubmissionDialog interface {
	SubmissionRefusal() string
	PromptSubmission(ctx context.Context, postID int64, hash string, approve bool)
}

func parseSubmitData(data string) (postID int64, hash string, approve bool, err error) {
	parts := strings.Split(strings.TrimPrefix(data, submitPrefix), ":")
	if len(parts) != 3 || (parts[2] != "0" && parts[2] != "1") {
		return 0, "", false, fmt.Errorf("bad submit data %q", data)
	}
	postID, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", false, fmt.Errorf("bad submit data %q", data)
	}
	return postID, parts[1], parts[2] == "1", nil
}

func (b *Service) onSubmitButton(ctx context.Context, cq *models.CallbackQuery, messageID int, dialog SubmissionDialog) {
	postID, hash, approve, err := parseSubmitData(cq.Data)
	if err != nil {
		b.chat.Answer(ctx, cq, "Кнопка устарела", false)
		return
	}

	b.postMu.Lock()
	defer b.postMu.Unlock()
	if messageID == 0 || messageID != b.active.MessageID {
		b.chat.Answer(ctx, cq, "Предпросмотр устарел", false)
		return
	}

	refusal := dialog.SubmissionRefusal()
	if refusal != "" {
		b.chat.Answer(ctx, cq, refusal, true)
		return
	}

	post, err := b.workingWeekPost(ctx)
	if err != nil || post.ID != postID || hashText(post.Text) != hash {
		b.chat.Answer(ctx, cq, "Пост изменился, свежий предпросмотр ниже", false)
		if err := b.showPreviewLocked(ctx, true, cardRequested, ""); err != nil {
			slog.Error("refresh submit preview", "error", err)
		}
		return
	}
	b.chat.Answer(ctx, cq, "", false)

	dialog.PromptSubmission(ctx, postID, hash, approve)
}

// PrepareSubmission повторно проверяет рабочий пост после ввода пароль-фразы
func (b *Service) PrepareSubmission(ctx context.Context, postID int64, hash string, approve bool) (store.WeekPost, corp.Job, error) {
	w, err := b.loadWeek(ctx)
	if err != nil {
		return store.WeekPost{}, corp.Job{}, err
	}
	if w.post.ID != postID || hashText(w.post.Text) != hash {
		return store.WeekPost{}, corp.Job{}, errors.New("week post changed")
	}
	job := corp.Job{RequestApproval: approve, KnownPeriods: w.unapproved}
	for _, wl := range w.pendingWorklogs() {
		job.Worklogs = append(job.Worklogs, corp.WorklogJob{
			IssueKey: wl.IssueKey, Date: wl.Date, Duration: wl.Duration(), Comment: wl.Comment(),
		})
	}
	return w.post, job, nil
}
