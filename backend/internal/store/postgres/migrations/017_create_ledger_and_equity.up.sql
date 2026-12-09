-- Venue ledger rows, how much of each ledger has been read, and equity snapshots,
-- to reconcile Gembo's P&L with what the venues say (issue #70).
CREATE TABLE IF NOT EXISTS ledger_entries (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id   UUID NOT NULL REFERENCES exchange_credentials(id) ON DELETE CASCADE,
    exchange_id     TEXT NOT NULL,
    entry_key       TEXT NOT NULL,
    entry_type      TEXT NOT NULL,
    symbol          TEXT NOT NULL DEFAULT '',
    currency        TEXT NOT NULL,
    balance_change  DECIMAL NOT NULL,
    price_pnl       DECIMAL NOT NULL DEFAULT 0,
    funding         DECIMAL NOT NULL DEFAULT 0,
    fee             DECIMAL NOT NULL DEFAULT 0,
    order_id        TEXT NOT NULL DEFAULT '',
    trade_id        TEXT NOT NULL DEFAULT '',
    client_order_id TEXT NOT NULL DEFAULT '',
    occurred_at     TIMESTAMPTZ NOT NULL,
    raw             JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A row of a venue's ledger is stored once per account.
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_entries_key ON ledger_entries (credential_id, entry_key);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_credential_time ON ledger_entries (credential_id, occurred_at);
CREATE INDEX IF NOT EXISTS idx_ledger_entries_user_time ON ledger_entries (user_id, occurred_at);

-- The span of a credential's ledger that has been read whole.
CREATE TABLE IF NOT EXISTS ledger_coverage (
    credential_id UUID PRIMARY KEY REFERENCES exchange_credentials(id) ON DELETE CASCADE,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    exchange_id   TEXT NOT NULL,
    covered_from  TIMESTAMPTZ NOT NULL,
    covered_to    TIMESTAMPTZ NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS equity_snapshots (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id  UUID NOT NULL REFERENCES exchange_credentials(id) ON DELETE CASCADE,
    exchange_id    TEXT NOT NULL,
    taken_at       TIMESTAMPTZ NOT NULL,
    reason         TEXT NOT NULL,
    -- NULL for a snapshot taken on a timer.
    position_id    UUID REFERENCES positions(id) ON DELETE SET NULL,
    currency       TEXT NOT NULL,
    total          DECIMAL NOT NULL,
    free           DECIMAL NOT NULL DEFAULT 0,
    used           DECIMAL NOT NULL DEFAULT 0,
    open_positions INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_equity_snapshots_credential_time ON equity_snapshots (credential_id, taken_at);
CREATE INDEX IF NOT EXISTS idx_equity_snapshots_user_time ON equity_snapshots (user_id, taken_at);
