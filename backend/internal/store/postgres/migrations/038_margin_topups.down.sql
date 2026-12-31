DROP INDEX IF EXISTS idx_margin_transfers_auto;
ALTER TABLE margin_transfers DROP COLUMN IF EXISTS source;
DROP TABLE IF EXISTS margin_topup_state;
DROP TABLE IF EXISTS margin_topups;
