-- Delivery of notifications (issue #358, design in #350): where a user wants
-- them pushed, and each push. New tables and two columns with a default or
-- NULL, so the release before this one keeps working.

CREATE TABLE IF NOT EXISTS notification_destinations (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL,
    name            TEXT NOT NULL,
    -- The address as it may be shown: its host and its last characters.
    target          TEXT NOT NULL,
    -- The address and the signing secret, encrypted with the notifications key.
    settings        TEXT NOT NULL,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    disabled_reason TEXT NOT NULL DEFAULT '',  -- why Gembo switched it off
    min_severity    TEXT NOT NULL DEFAULT 'info' CHECK (min_severity IN ('critical', 'warning', 'info')),
    topics          TEXT[] NOT NULL DEFAULT '{}',  -- patterns; none is every topic
    minimal         BOOLEAN NOT NULL DEFAULT FALSE,
    held_until      TIMESTAMPTZ,  -- the receiver asked to be left until then
    created_at      TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS idx_notification_destinations_user ON notification_destinations (user_id, created_at);

-- One notification to one destination: the queue of the notifier, and the
-- record of what was sent.
CREATE TABLE IF NOT EXISTS notification_deliveries (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    notification_id UUID NOT NULL REFERENCES notifications(id) ON DELETE CASCADE,
    destination_id  UUID NOT NULL REFERENCES notification_destinations(id) ON DELETE CASCADE,
    number          BIGINT NOT NULL,    -- the notification's: the order of the queue
    severity_rank   SMALLINT NOT NULL,  -- lower goes first
    state           TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sending', 'delivered', 'failed')),
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    claim           UUID,               -- of the send under way
    claimed_until   TIMESTAMPTZ,        -- after which another may take it
    last_error      TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    delivered_at    TIMESTAMPTZ
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_notification_deliveries ON notification_deliveries (notification_id, destination_id);
CREATE INDEX IF NOT EXISTS idx_notification_deliveries_open ON notification_deliveries (destination_id, severity_rank, number)
    WHERE state IN ('pending', 'sending');
CREATE INDEX IF NOT EXISTS idx_notification_deliveries_destination ON notification_deliveries (destination_id, created_at);

-- A test notification is for the one destination it tests, and no other.
ALTER TABLE notifications ADD COLUMN IF NOT EXISTS only_destination_id UUID;

-- How many deliveries were waiting at the notifier's last heartbeat.
ALTER TABLE notifier_status ADD COLUMN IF NOT EXISTS delivery_backlog BIGINT NOT NULL DEFAULT 0;
