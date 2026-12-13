ALTER TABLE orders DROP COLUMN IF EXISTS predicted_price;
ALTER TABLE orders DROP COLUMN IF EXISTS quoted_price;
ALTER TABLE positions DROP COLUMN IF EXISTS short_exit_impact_pct;
ALTER TABLE positions DROP COLUMN IF EXISTS long_exit_impact_pct;
ALTER TABLE positions RENAME COLUMN max_impact_pct TO slippage_pct;
