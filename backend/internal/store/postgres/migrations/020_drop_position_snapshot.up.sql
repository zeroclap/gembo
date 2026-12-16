-- The offer a position was opened on is deals.offer_at_create, beside offer_shown
-- and offer_drift (issues #210 and #213). Every position has had a deal since 019
-- backfilled them, and nothing reads the column any more.
ALTER TABLE positions DROP COLUMN IF EXISTS snapshot;
