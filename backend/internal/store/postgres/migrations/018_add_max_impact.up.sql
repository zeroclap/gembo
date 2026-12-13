-- Max impact when opening (issue #177). The typed slippage of a stepped open is
-- the same limit, now read from the order books, so its column is renamed.
ALTER TABLE positions RENAME COLUMN slippage_pct TO max_impact_pct;

-- The impact of closing that the books showed at the open, for display only.
ALTER TABLE positions ADD COLUMN IF NOT EXISTS long_exit_impact_pct DECIMAL;
ALTER TABLE positions ADD COLUMN IF NOT EXISTS short_exit_impact_pct DECIMAL;

-- The best price and the predicted average fill of an open order, from the book
-- read right before it was sent. NULL when no book was read for it.
ALTER TABLE orders ADD COLUMN IF NOT EXISTS quoted_price DECIMAL;
ALTER TABLE orders ADD COLUMN IF NOT EXISTS predicted_price DECIMAL;
