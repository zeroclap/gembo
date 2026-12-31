-- Closing in time (issue #379, phase 4 of #348): each position's opt-in to being
-- closed before a venue takes one of its legs, and what has been told of a
-- position that was due and was not closed. New tables only, so the release
-- before this one keeps working.

CREATE TABLE IF NOT EXISTS margin_closes (
    position_id UUID PRIMARY KEY REFERENCES positions(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    close_pct   DECIMAL NOT NULL,
    set_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (close_pct > 0 AND close_pct <= 90)
);

-- Why a position that was due to be closed is not, and what was told of it, so
-- that a restart says nothing twice. Switching the opt-in off forgets it.
CREATE TABLE IF NOT EXISTS margin_close_state (
    position_id UUID NOT NULL REFERENCES margin_closes(position_id) ON DELETE CASCADE,
    leg         TEXT NOT NULL CHECK (leg IN ('long', 'short')),
    user_id     UUID NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    since       TIMESTAMPTZ,
    told        TEXT[] NOT NULL DEFAULT '{}',
    clear_since TIMESTAMPTZ,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (position_id, leg)
);
