-- A user's pause of their own trading (issue #398): while a row is here, nothing
-- of that user's that opens or increases exposure is sent. A release before this
-- one does not read it.
CREATE TABLE IF NOT EXISTS trading_pauses (
    user_id   UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
