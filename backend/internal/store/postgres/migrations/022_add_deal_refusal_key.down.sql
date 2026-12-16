-- The refused deals stay, as failed ones.
DROP INDEX IF EXISTS uq_deals_refusal;
ALTER TABLE deals DROP COLUMN IF EXISTS refusal_key;
