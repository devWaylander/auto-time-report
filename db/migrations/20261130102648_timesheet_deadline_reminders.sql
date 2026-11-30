-- migrate:up
ALTER TABLE user_settings ADD COLUMN deadline_enabled INTEGER NOT NULL DEFAULT 1 CHECK (deadline_enabled IN (0, 1));
ALTER TABLE user_settings ADD COLUMN deadline_time TEXT NOT NULL DEFAULT '14:00'
    CHECK (deadline_time GLOB '[01][0-9]:[0-5][0-9]' OR deadline_time GLOB '2[0-3]:[0-5][0-9]');

ALTER TABLE notifications RENAME TO previous_notifications;
CREATE TABLE notifications (
    id          INTEGER PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL CHECK (kind IN ('daily', 'weekly', 'deadline')),
    target_date TEXT    NOT NULL CHECK (date(target_date) IS target_date),
    sent_at     TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
        CHECK (strftime('%Y-%m-%dT%H:%M:%SZ', sent_at) IS sent_at),
    message_id  INTEGER CHECK (message_id > 0),
    UNIQUE (user_id, kind, target_date)
) STRICT;
INSERT INTO notifications (id, user_id, kind, target_date, sent_at, message_id)
SELECT id, user_id, kind, target_date, sent_at, message_id FROM previous_notifications;
DROP TABLE previous_notifications;

-- migrate:down
ALTER TABLE user_settings DROP COLUMN deadline_time;
ALTER TABLE user_settings DROP COLUMN deadline_enabled;

ALTER TABLE notifications RENAME TO previous_notifications;
CREATE TABLE notifications (
    id          INTEGER PRIMARY KEY,
    user_id     INTEGER NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind        TEXT    NOT NULL CHECK (kind IN ('daily', 'weekly')),
    target_date TEXT    NOT NULL CHECK (date(target_date) IS target_date),
    sent_at     TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
        CHECK (strftime('%Y-%m-%dT%H:%M:%SZ', sent_at) IS sent_at),
    message_id  INTEGER CHECK (message_id > 0),
    UNIQUE (user_id, kind, target_date)
) STRICT;
INSERT INTO notifications (id, user_id, kind, target_date, sent_at, message_id)
SELECT id, user_id, kind, target_date, sent_at, message_id FROM previous_notifications WHERE kind IN ('daily', 'weekly');
DROP TABLE previous_notifications;
