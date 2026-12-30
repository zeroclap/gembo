-- The entry and exit of a deal by rules (issue #362): one row a deal. A release
-- before this one reads neither the table nor the new order columns, and does
-- not enter a deal that has rules, since it states no minimum edge.
CREATE TABLE IF NOT EXISTS work_orders (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    deal_id          UUID NOT NULL REFERENCES deals(id) ON DELETE CASCADE,
    position_id      UUID REFERENCES positions(id) ON DELETE SET NULL,
    phase            TEXT NOT NULL CHECK (phase IN ('entry', 'exit')),
    state            TEXT NOT NULL CHECK (state IN ('waiting', 'sending', 'ended')),
    entry_terms      JSONB,
    exit_terms       JSONB,
    chunks           INTEGER NOT NULL DEFAULT 0,
    progress         JSONB NOT NULL DEFAULT '{}',
    baseline         JSONB NOT NULL DEFAULT '{}',
    hold_reason      TEXT NOT NULL DEFAULT '',
    hold_detail      TEXT NOT NULL DEFAULT '',
    entry_end_reason TEXT NOT NULL DEFAULT '',
    end_reason       TEXT NOT NULL DEFAULT '',
    created_by       JSONB NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at         TIMESTAMPTZ
);
-- At most one order that has not ended for a position, and for a deal.
CREATE UNIQUE INDEX IF NOT EXISTS work_orders_active_position ON work_orders (position_id) WHERE state <> 'ended';
CREATE UNIQUE INDEX IF NOT EXISTS work_orders_active_deal ON work_orders (deal_id) WHERE state <> 'ended';
CREATE INDEX IF NOT EXISTS work_orders_user ON work_orders (user_id, created_at DESC);
-- The chunk an order is of, of an order of a work order.
ALTER TABLE orders ADD COLUMN IF NOT EXISTS work_order_id UUID, ADD COLUMN IF NOT EXISTS work_chunk INTEGER;
