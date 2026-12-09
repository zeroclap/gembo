DROP INDEX IF EXISTS idx_orders_unresolved;
DROP INDEX IF EXISTS idx_orders_client_order_id;
ALTER TABLE orders DROP COLUMN IF EXISTS step;
ALTER TABLE orders DROP COLUMN IF EXISTS client_order_id;
