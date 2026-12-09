-- Venue fills and the P&L computed from them (issue #69).
CREATE TABLE IF NOT EXISTS fills (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id           UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    position_id       UUID NOT NULL REFERENCES positions(id) ON DELETE CASCADE,
    -- NULL for a fill of an order Gembo did not send.
    order_id          UUID REFERENCES orders(id) ON DELETE CASCADE,
    exchange_id       TEXT NOT NULL,
    exchange_order_id TEXT NOT NULL DEFAULT '',
    trade_id          TEXT NOT NULL,
    symbol            TEXT NOT NULL,
    side              TEXT NOT NULL,
    leg               TEXT NOT NULL,
    action            TEXT NOT NULL,
    price             DECIMAL NOT NULL,
    qty               DECIMAL NOT NULL,
    contract_size     DECIMAL NOT NULL,
    fee_cost          DECIMAL NOT NULL DEFAULT 0,
    fee_currency      TEXT NOT NULL DEFAULT '',
    liquidity         TEXT NOT NULL DEFAULT '',
    fee_price         DECIMAL,
    fee_price_source  TEXT NOT NULL DEFAULT '',
    filled_at         TIMESTAMPTZ NOT NULL,
    raw               JSONB,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- A venue trade belongs to one position, and is stored once.
CREATE UNIQUE INDEX IF NOT EXISTS uq_fills_trade ON fills (user_id, exchange_id, symbol, trade_id);
CREATE INDEX IF NOT EXISTS idx_fills_position ON fills (user_id, position_id);

CREATE TABLE IF NOT EXISTS position_pnl (
    position_id UUID PRIMARY KEY REFERENCES positions(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    complete    BOOLEAN NOT NULL,
    status      TEXT NOT NULL,
    report      JSONB NOT NULL,
    computed_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_position_pnl_user ON position_pnl (user_id);
