-- A refused POST /v1/deals is kept as a failed deal with no position (issue
-- #215). refusal_key says which refusal it is, and on which UTC day: the unique
-- index stores one of each per user and day. Only such a deal has one.
ALTER TABLE deals ADD COLUMN IF NOT EXISTS refusal_key TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS uq_deals_refusal ON deals (user_id, refusal_key) WHERE refusal_key IS NOT NULL;
