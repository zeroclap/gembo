-- Automatic margin top-up (issue #377, phase 3 of #348): each position's opt-in,
-- what has been told of a leg that could not be topped up, and who asked for a
-- margin transfer. New tables and a column with a default, so the release before
-- this one keeps working.

CREATE TABLE IF NOT EXISTS margin_topups (
    position_id UUID PRIMARY KEY REFERENCES positions(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    trigger_pct DECIMAL NOT NULL,
    target_pct  DECIMAL NOT NULL,
    set_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (trigger_pct > 0 AND trigger_pct < target_pct AND target_pct <= 90)
);

-- Why a leg that needs margin is given none, and what was told of it, so that a
-- restart says nothing twice. Switching the opt-in off forgets it.
CREATE TABLE IF NOT EXISTS margin_topup_state (
    position_id UUID NOT NULL REFERENCES margin_topups(position_id) ON DELETE CASCADE,
    leg         TEXT NOT NULL CHECK (leg IN ('long', 'short')),
    user_id     UUID NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    since       TIMESTAMPTZ,
    told        TEXT[] NOT NULL DEFAULT '{}',
    clear_since TIMESTAMPTZ,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (position_id, leg)
);

ALTER TABLE margin_transfers ADD COLUMN IF NOT EXISTS source TEXT NOT NULL DEFAULT 'operator';
-- What automatic top-ups sent of an account today, which the order guard reads
-- before each one.
CREATE INDEX IF NOT EXISTS idx_margin_transfers_auto ON margin_transfers (credential_id, requested_at)
    WHERE source = 'auto';
