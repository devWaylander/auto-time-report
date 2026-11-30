package store

import (
	"context"
	"database/sql"
	"fmt"
)

// WeekCardCleanup описывает оставшееся действие с прежней карточкой.
// При наличии ArchivePostID показываем сохранённый итог, иначе удаляем или сворачиваем сообщение
type WeekCardCleanup struct {
	MessageID     int
	ArchivePostID int64
	FallbackText  string
}

func queueWeekCard(ctx context.Context, tx *sql.Tx, userID int64, card WeekCardCleanup) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO week_card_cleanup (user_id, message_id, archive_post_id, fallback_text) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, message_id) DO UPDATE SET archive_post_id = excluded.archive_post_id, fallback_text = excluded.fallback_text`,
		userID, card.MessageID, nullID(card.ArchivePostID), card.FallbackText)
	return err
}

func (s *Store) SaveArchiveMessage(ctx context.Context, userID, postID int64, messageID int) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		return setArchiveMessage(ctx, tx, userID, postID, messageID)
	})
}

func setArchiveMessage(ctx context.Context, tx *sql.Tx, userID, postID int64, messageID int) error {
	var previous int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(archive_message_id, 0) FROM week_posts
		WHERE user_id = ? AND id = ? AND archive_text IS NOT NULL`, userID, postID).Scan(&previous)
	if err != nil {
		return fmt.Errorf("read previous archive message: %w", err)
	}
	if previous != 0 && previous != messageID {
		if err := queueWeekCard(ctx, tx, userID, WeekCardCleanup{MessageID: previous, FallbackText: "Итог недели обновлён"}); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE week_posts SET archive_message_id = ? WHERE id = ?`, messageID, postID)
	return err
}

func (s *Store) PendingWeekCards(ctx context.Context, userID int64) ([]WeekCardCleanup, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message_id, COALESCE(archive_post_id, 0), fallback_text
		FROM week_card_cleanup WHERE user_id = ? ORDER BY message_id`, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cards []WeekCardCleanup
	for rows.Next() {
		var c WeekCardCleanup
		if err := rows.Scan(&c.MessageID, &c.ArchivePostID, &c.FallbackText); err != nil {
			return nil, err
		}
		cards = append(cards, c)
	}
	return cards, rows.Err()
}

func (s *Store) ClearWeekCardCleanup(ctx context.Context, userID int64, messageID int) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM week_card_cleanup WHERE user_id = ? AND message_id = ?`, userID, messageID)
	return err
}

// ForgetHiddenWeekCard отвязывает скрытое сообщение от активной карточки, итога и ожидающей уборки
func (s *Store) ForgetHiddenWeekCard(ctx context.Context, userID int64, messageID int) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM active_week_views WHERE user_id = ? AND message_id = ?`, userID, messageID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM week_card_cleanup WHERE user_id = ? AND message_id = ?`, userID, messageID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE week_posts SET archive_message_id = NULL WHERE user_id = ? AND archive_message_id = ?`, userID, messageID)
		return err
	})
}

// CloseUnclosedWeek фиксирует итог и действия с обеими карточками до первого обращения к Telegram
func (s *Store) CloseUnclosedWeek(ctx context.Context, post WeekPost, text string, messageID int) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE week_posts SET archive_text = ?, workflow = 'ready', unclosed_notice_id = NULL WHERE id = ?`, text, post.ID); err != nil {
			return err
		}
		if messageID != 0 {
			if err := setArchiveMessage(ctx, tx, post.UserID, post.ID, messageID); err != nil {
				return err
			}
			if err := queueWeekCard(ctx, tx, post.UserID, WeekCardCleanup{MessageID: messageID, ArchivePostID: post.ID, FallbackText: "Неделя закрыта"}); err != nil {
				return err
			}
		}
		if post.UnclosedNoticeID != 0 {
			if err := queueWeekCard(ctx, tx, post.UserID, WeekCardCleanup{MessageID: post.UnclosedNoticeID, FallbackText: "Неделя закрыта"}); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM active_week_views WHERE user_id = ? AND post_id = ?`, post.UserID, post.ID)
		return err
	})
}
