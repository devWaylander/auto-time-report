-- migrate:up
CREATE TABLE week_card_cleanup (
    user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    message_id INTEGER NOT NULL CHECK (message_id > 0),
    archive_post_id INTEGER REFERENCES week_posts(id) ON DELETE SET NULL,
    fallback_text TEXT NOT NULL,
    PRIMARY KEY (user_id, message_id)
) STRICT;

ALTER TABLE week_posts ADD COLUMN workflow TEXT NOT NULL DEFAULT 'ready' CHECK (workflow IN ('legacy','ready','waiting'));
ALTER TABLE week_posts ADD COLUMN unclosed_notice_id INTEGER CHECK (unclosed_notice_id > 0);
-- До обновления две недели уже могли пересечься. Сохраняем последнюю, её
-- незакрытую предшественницу и неделю из активной карточки. Остальное остаётся в истории
WITH latest AS (
    SELECT * FROM week_posts WHERE id IN (SELECT MAX(id) FROM week_posts GROUP BY user_id, chat_id)
)
UPDATE week_posts AS p SET workflow = 'legacy'
WHERE p.id NOT IN (SELECT id FROM latest)
  AND p.id NOT IN (SELECT post_id FROM active_week_views WHERE post_id IS NOT NULL)
  AND NOT EXISTS (
      SELECT 1 FROM latest l WHERE l.user_id = p.user_id AND l.chat_id = p.chat_id
        AND l.archive_text IS NULL AND l.week_start = date(p.week_start, '+7 days')
  );

UPDATE week_posts AS newer SET workflow = 'waiting'
WHERE newer.workflow = 'ready' AND newer.archive_text IS NULL AND EXISTS (
    SELECT 1 FROM week_posts older WHERE older.user_id = newer.user_id AND older.chat_id = newer.chat_id
      AND older.workflow != 'legacy' AND older.archive_text IS NULL
      AND COALESCE(older.week_start, older.posted_at) < COALESCE(newer.week_start, newer.posted_at)
);

-- migrate:down
ALTER TABLE week_posts DROP COLUMN unclosed_notice_id;
ALTER TABLE week_posts DROP COLUMN workflow;
DROP TABLE week_card_cleanup;
