-- Liquidation warnings (issue #360, phase 2 of #348): each user's levels, and
-- what the risk watcher has told of each leg. New tables only, so the release
-- before this one keeps working.

CREATE TABLE IF NOT EXISTS liquidation_levels (
    user_id    UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    warn_pct   DECIMAL NOT NULL,
    urgent_pct DECIMAL NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (urgent_pct > 0 AND urgent_pct <= warn_pct AND warn_pct <= 90)
);

-- What has been told of a leg, so that a restart says nothing twice.
CREATE TABLE IF NOT EXISTS position_risk_watch (
    position_id   UUID NOT NULL REFERENCES positions(id) ON DELETE CASCADE,
    leg           TEXT NOT NULL CHECK (leg IN ('long', 'short')),
    user_id       UUID NOT NULL,
    level         SMALLINT NOT NULL DEFAULT 0,
    episode       BIGINT NOT NULL DEFAULT 0,
    clear_since   TIMESTAMPTZ,
    unknown_since TIMESTAMPTZ,
    unknown_told  BOOLEAN NOT NULL DEFAULT FALSE,
    known_since   TIMESTAMPTZ,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (position_id, leg)
);
