-- Moves of money an operator declared, followed until they arrive, and where the
-- user wants each coin to be (issue #382, phase 2 of #344). New tables only, so
-- the release before this one keeps working.

CREATE TABLE IF NOT EXISTS transfers (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    status     TEXT NOT NULL CHECK (status IN ('waiting', 'sent', 'credited', 'cancelled', 'expired')),
    -- The transfer with its steps (domain.Transfer). It keeps the ids of the
    -- accounts and movements it names, and outlives a key that is removed.
    body       JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS transfers_user ON transfers (user_id, created_at);
CREATE INDEX IF NOT EXISTS transfers_open ON transfers (user_id) WHERE status IN ('waiting', 'sent');

CREATE TABLE IF NOT EXISTS rebalance_settings (
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    coin       TEXT NOT NULL CHECK (coin <> ''),
    body       JSONB NOT NULL, -- domain.RebalanceSettings
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, coin)
);
