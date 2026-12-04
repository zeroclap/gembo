-- State of the order guard (issue #66): the kill switch, the settings that
-- position-manager enforces, and the realized P&L of reduce-only fills, which
-- the daily loss cap is judged on. All of it must survive a restart.
CREATE TABLE IF NOT EXISTS order_guard (
    id          SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    halted      BOOLEAN NOT NULL DEFAULT FALSE,
    halt_reason TEXT NOT NULL DEFAULT '',
    halted_at   TIMESTAMPTZ,
    settings    JSONB,
    settings_at TIMESTAMPTZ
);

INSERT INTO order_guard (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

-- No foreign key to positions: a loss stays counted when its position is deleted.
CREATE TABLE IF NOT EXISTS order_guard_realized_pnl (
    id          BIGSERIAL PRIMARY KEY,
    position_id TEXT NOT NULL,
    exchange_id TEXT NOT NULL,
    leg         TEXT NOT NULL,
    pnl         DECIMAL NOT NULL,
    realized_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_order_guard_realized_pnl_at ON order_guard_realized_pnl(realized_at);
