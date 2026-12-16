-- The legs that a venue forced contracts off by itself, a liquidation or an
-- auto-deleveraging (issue #221): an array of domain.LegLiquidation, NULL when
-- there is none. It makes "liquidated" the close reason of a position whose leg
-- was taken whole.
ALTER TABLE positions ADD COLUMN IF NOT EXISTS liquidations JSONB;
