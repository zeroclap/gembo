-- Nothing evaluates an armed deal without this: it ends as cancelled, with
-- nothing sent.
UPDATE deals SET state = 'cancelled',
    ended_at = COALESCE(ended_at, NOW()),
    end_reason = COALESCE(end_reason, 'cancelled')
WHERE state = 'armed';

DROP INDEX IF EXISTS idx_deals_armed;
ALTER TABLE deals DROP CONSTRAINT IF EXISTS deals_armed_expiry_ck;
ALTER TABLE deals DROP COLUMN IF EXISTS expires_at;
