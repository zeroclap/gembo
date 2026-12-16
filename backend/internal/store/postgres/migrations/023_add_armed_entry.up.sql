-- Armed entry (issue #216): a deal in state 'armed' waits, until expires_at, for
-- position-manager to find its conditions met. The column stays on a deal that
-- entered, and marks it as one that was armed.
ALTER TABLE deals ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
-- No armed deal waits forever.
ALTER TABLE deals
    DROP CONSTRAINT IF EXISTS deals_armed_expiry_ck,
    ADD CONSTRAINT deals_armed_expiry_ck CHECK (state <> 'armed' OR expires_at IS NOT NULL);
-- position-manager reads the armed deals of every user every few seconds.
CREATE INDEX IF NOT EXISTS idx_deals_armed ON deals (expires_at) WHERE state = 'armed';
