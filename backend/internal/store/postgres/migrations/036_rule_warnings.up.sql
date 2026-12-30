-- Messages of an entry or exit by rules (issue #371, phase 2 of #349): each
-- user's distances at which a rule is close, and what position-manager has told
-- of each work order. New tables and an index only, so the release before this
-- one keeps working.

CREATE TABLE IF NOT EXISTS rule_warning_distances (
    user_id         UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    funding_apr_pct DECIMAL,
    spread_pct      DECIMAL,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (funding_apr_pct > 0 AND funding_apr_pct <= 1000),
    CHECK (spread_pct > 0 AND spread_pct <= 100)
);

-- What has been told of a work order, so that a restart says nothing twice.
CREATE TABLE IF NOT EXISTS work_order_watch (
    work_order_id UUID PRIMARY KEY REFERENCES work_orders(id) ON DELETE CASCADE,
    user_id       UUID NOT NULL,
    state         JSONB NOT NULL,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- notifier asks of a deal's events whether the deal has rules.
CREATE INDEX IF NOT EXISTS work_orders_deal ON work_orders (deal_id);
