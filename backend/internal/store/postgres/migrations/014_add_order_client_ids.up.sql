-- Client order IDs (issue #67). An order is stored with the ID it will be sent
-- with before it is sent, so that an order whose call failed can be asked for by
-- that ID. step counts the orders of one leg and action of one position from 1;
-- the ID is derived from the position, leg, action and step.
--
-- Orders written before this have neither: client_order_id stays NULL and step 0.
ALTER TABLE orders ADD COLUMN IF NOT EXISTS client_order_id TEXT;
ALTER TABLE orders ADD COLUMN IF NOT EXISTS step INTEGER NOT NULL DEFAULT 0;

-- The venue refuses a second order with an ID it has; this refuses a second
-- record, so that two senders racing for the same step cannot both send it.
CREATE UNIQUE INDEX IF NOT EXISTS idx_orders_client_order_id
    ON orders (exchange_id, client_order_id)
    WHERE client_order_id IS NOT NULL;

-- Startup reconciliation reads the orders whose result is not known.
CREATE INDEX IF NOT EXISTS idx_orders_unresolved
    ON orders (status)
    WHERE status IN ('pending', 'submitted', 'unknown', 'open');
