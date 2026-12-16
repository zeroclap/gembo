-- A deal in one of the states that are removed never had a position: it ends as
-- cancelled, which the constraint of before allows.
UPDATE deals SET state = 'cancelled',
    ended_at = COALESCE(ended_at, NOW()),
    end_reason = COALESCE(end_reason, 'cancelled')
WHERE state IN ('proposed','armed','expired');

ALTER TABLE deals
    DROP CONSTRAINT IF EXISTS deals_state_ck,
    ADD CONSTRAINT deals_state_ck CHECK (state IN
        ('entering','held','exiting','closed','cancelled','failed'));
