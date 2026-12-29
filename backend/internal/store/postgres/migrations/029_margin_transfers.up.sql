-- A margin transfer is stored before it is sent, and ends done, failed or
-- unknown (issue #352). A new table, so the release before this one keeps
-- working.
CREATE TABLE IF NOT EXISTS margin_transfers (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       UUID NOT NULL,
    position_id   UUID NOT NULL REFERENCES positions(id) ON DELETE CASCADE,
    leg           TEXT NOT NULL CHECK (leg IN ('long', 'short')),
    exchange_id   TEXT NOT NULL,
    credential_id UUID NOT NULL,
    coin          TEXT NOT NULL,
    amount        DECIMAL NOT NULL CHECK (amount > 0),
    state         TEXT NOT NULL CHECK (state IN ('requested', 'sending', 'done', 'failed', 'unknown')),
    error         TEXT,
    requested_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at       TIMESTAMPTZ,
    finished_at   TIMESTAMPTZ,
    before_read   JSONB,
    after_read    JSONB
);

-- One transfer at a time on a leg.
CREATE UNIQUE INDEX IF NOT EXISTS uq_margin_transfers_in_flight ON margin_transfers (position_id, leg)
    WHERE state IN ('requested', 'sending');
CREATE INDEX IF NOT EXISTS idx_margin_transfers_position ON margin_transfers (user_id, position_id, requested_at);
