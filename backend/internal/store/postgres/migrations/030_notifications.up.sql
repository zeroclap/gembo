-- Notifications (issue #356, design in #350): each user's inbox, and what
-- notifier has read of the deal timeline. New tables and one nullable column, so
-- the release before this one keeps working.

-- The order of the inbox. A sequence, so that deleting old rows never gives a
-- number twice and a client's "after" stays good.
CREATE SEQUENCE IF NOT EXISTS notification_numbers;

CREATE TABLE IF NOT EXISTS notifications (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    number      BIGINT,           -- given by notifier; not listed without one
    topic       TEXT NOT NULL,
    severity    TEXT NOT NULL CHECK (severity IN ('critical', 'warning', 'info')),
    title       TEXT NOT NULL,
    body        TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',  -- a redacted error text: never sent out
    deal_id     UUID,             -- no foreign keys: a message outlives what it is about
    position_id UUID,
    venue       TEXT NOT NULL DEFAULT '',
    symbol      TEXT NOT NULL DEFAULT '',
    data        JSONB NOT NULL DEFAULT '{}' CHECK (pg_column_size(data) <= 8192),
    dedupe_key  TEXT NOT NULL,
    group_key   TEXT NOT NULL DEFAULT '',
    occurred_at TIMESTAMPTZ NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    read_at     TIMESTAMPTZ
);

-- Raising the same thing twice stores one.
CREATE UNIQUE INDEX IF NOT EXISTS uq_notifications_dedupe ON notifications (user_id, dedupe_key);
CREATE UNIQUE INDEX IF NOT EXISTS uq_notifications_number ON notifications (number) WHERE number IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_notifications_inbox ON notifications (user_id, number DESC) WHERE number IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_notifications_unread ON notifications (user_id) WHERE read_at IS NULL AND number IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_notifications_unnumbered ON notifications (created_at) WHERE number IS NULL;
CREATE INDEX IF NOT EXISTS idx_notifications_created ON notifications (created_at);

-- NULL is an event that notifier has not read. Not "everything after the last
-- id": an event can commit after one with a higher id. What happened before this
-- is not news.
ALTER TABLE deal_events ADD COLUMN IF NOT EXISTS notified_at TIMESTAMPTZ;
UPDATE deal_events SET notified_at = NOW() WHERE notified_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_deal_events_unnotified ON deal_events (id) WHERE notified_at IS NULL;

-- notifier's heartbeat: one row, once it has run.
CREATE TABLE IF NOT EXISTS notifier_status (
    id      SMALLINT PRIMARY KEY CHECK (id = 1),
    seen_at TIMESTAMPTZ NOT NULL,
    backlog BIGINT NOT NULL
);
