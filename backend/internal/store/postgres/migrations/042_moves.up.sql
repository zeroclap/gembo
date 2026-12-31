-- Moves of money that Gembo sends between wallets and between accounts of one
-- venue (issue #384, phase 3 of #344). New tables and columns that are nullable
-- or have a default only, so the release before this one keeps working.

-- Who may have Gembo move money. Off until given (create-user -can-move-funds).
ALTER TABLE users ADD COLUMN IF NOT EXISTS can_move_funds BOOLEAN NOT NULL DEFAULT FALSE;

-- How the venue names an account where its transfers go by name: the email of a
-- Binance sub-account, the name of an OKX one. The user states it.
ALTER TABLE venue_accounts ADD COLUMN IF NOT EXISTS venue_name TEXT NOT NULL DEFAULT '';

-- Keys that may move money, apart from every other key: sealed to wallet-manager,
-- which alone can open them. One account has one, and one account at a venue is
-- one user's.
CREATE TABLE IF NOT EXISTS venue_transfer_keys (
    id          UUID PRIMARY KEY,
    user_id     UUID NOT NULL,
    account_id  UUID NOT NULL,
    exchange_id TEXT NOT NULL,
    venue_uid   TEXT NOT NULL CHECK (venue_uid <> ''),
    title       TEXT NOT NULL,
    key_hint    TEXT NOT NULL, -- the last characters of the API key
    key_fingerprint TEXT NOT NULL CHECK (key_fingerprint <> ''), -- SHA-256 of the API key
    sealed      BYTEA NOT NULL,
    key_check   JSONB NOT NULL, -- domain.KeyCheck
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    FOREIGN KEY (account_id, user_id) REFERENCES venue_accounts(id, user_id) ON DELETE CASCADE,
    UNIQUE (account_id),
    UNIQUE (exchange_id, venue_uid)
);
CREATE INDEX IF NOT EXISTS venue_transfer_keys_user ON venue_transfer_keys (user_id);

-- The sending of a transfer. A transfer made by hand has none. The release before
-- this one writes neither of these, so they stay.
ALTER TABLE transfers
    ADD COLUMN IF NOT EXISTS send_state     TEXT,
    ADD COLUMN IF NOT EXISTS send_reason    TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS approved_at    TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS approved_until TIMESTAMPTZ,
    -- When the amount was first counted against the caps.
    ADD COLUMN IF NOT EXISTS reserved_at    TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS transfers_to_send ON transfers (updated_at) WHERE send_state IN ('approved', 'sending');
CREATE INDEX IF NOT EXISTS transfers_reserved ON transfers (user_id, reserved_at) WHERE reserved_at IS NOT NULL;

-- One call to a venue each. A step is claimed (submitting) before it is sent.
CREATE TABLE IF NOT EXISTS transfer_steps (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transfer_id     UUID NOT NULL REFERENCES transfers(id) ON DELETE CASCADE,
    user_id         UUID NOT NULL,
    n               INTEGER NOT NULL,
    kind            TEXT NOT NULL,
    exchange_id     TEXT NOT NULL,
    from_account_id UUID NOT NULL,
    from_wallet     TEXT NOT NULL,
    to_account_id   UUID NOT NULL,
    to_wallet       TEXT NOT NULL,
    amount          NUMERIC NOT NULL CHECK (amount > 0),
    key_account_id  UUID NOT NULL, -- whose transfer key sends it
    state           TEXT NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    client_id       TEXT NOT NULL DEFAULT '', -- our id of the call
    venue_id        TEXT NOT NULL DEFAULT '', -- the venue's
    reason          TEXT NOT NULL DEFAULT '', -- a code of ours
    proof           TEXT NOT NULL DEFAULT '',
    claimed_at      TIMESTAMPTZ,
    sent_at         TIMESTAMPTZ,
    credited_at     TIMESTAMPTZ,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (transfer_id, n)
);
-- One step under way for an account at a time, so that a venue that takes no id
-- of ours can be matched.
CREATE UNIQUE INDEX IF NOT EXISTS transfer_steps_one_in_flight ON transfer_steps (from_account_id)
    WHERE state IN ('submitting', 'submitted', 'unknown');
CREATE INDEX IF NOT EXISTS transfer_steps_user ON transfer_steps (user_id, transfer_id);

-- What happened to a transfer that Gembo sends. Only added to.
CREATE TABLE IF NOT EXISTS transfer_events (
    id          BIGSERIAL PRIMARY KEY,
    transfer_id UUID NOT NULL REFERENCES transfers(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL,
    step        INTEGER NOT NULL DEFAULT 0, -- 0 for the transfer as a whole
    kind        TEXT NOT NULL,
    data        JSONB NOT NULL DEFAULT '{}',
    at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS transfer_events_transfer ON transfer_events (transfer_id, id);

-- A user's own caps, per coin. The platform's ceilings are in its configuration.
CREATE TABLE IF NOT EXISTS transfer_limits (
    user_id                 UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    coin                    TEXT NOT NULL CHECK (coin <> ''),
    per_transfer            NUMERIC NOT NULL CHECK (per_transfer > 0),
    per_day                 NUMERIC NOT NULL CHECK (per_day > 0),
    per_destination_per_day NUMERIC NOT NULL CHECK (per_destination_per_day > 0),
    in_transit              NUMERIC NOT NULL CHECK (in_transit > 0),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_id, coin)
);

-- A user who has stopped their own moves.
CREATE TABLE IF NOT EXISTS transfer_pauses (
    user_id   UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    paused_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- What wallet-manager runs with, so that the API can say it.
CREATE TABLE IF NOT EXISTS wallet_manager (
    id       BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id),
    settings JSONB NOT NULL,
    seen_at  TIMESTAMPTZ NOT NULL
);
