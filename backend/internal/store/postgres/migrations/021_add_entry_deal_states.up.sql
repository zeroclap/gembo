-- The states of a deal that has no position yet (issue #214): proposed, waiting
-- for the operator; armed, waiting for its conditions; and expired, which never
-- entered. Nothing makes a proposed or armed deal yet (issue #216).
ALTER TABLE deals
    DROP CONSTRAINT IF EXISTS deals_state_ck,
    ADD CONSTRAINT deals_state_ck CHECK (state IN
        ('proposed','armed','expired','entering','held','exiting','closed','cancelled','failed'));
