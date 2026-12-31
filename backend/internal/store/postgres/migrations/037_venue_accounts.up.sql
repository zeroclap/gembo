-- Accounts at the venues, their read-only keys and what moved in and out of them
-- (issue #374, phase 1 of #344). New tables and nullable columns only, so the
-- release before this one keeps working.

CREATE TABLE IF NOT EXISTS venue_accounts (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    exchange_id   TEXT NOT NULL,
    venue_uid     TEXT NOT NULL CHECK (venue_uid <> ''),
    kind          TEXT NOT NULL DEFAULT 'unknown' CHECK (kind IN ('unknown', 'master', 'sub', 'wallet')),
    kind_source   TEXT NOT NULL DEFAULT '',
    parent_uid    TEXT NOT NULL DEFAULT '',
    parent_source TEXT NOT NULL DEFAULT '',
    label         TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (user_id, exchange_id, venue_uid),
    UNIQUE (id, user_id)
);

-- Which account a trading credential's key belongs to, and the last check of it.
-- Null until the venue has been asked.
ALTER TABLE exchange_credentials
    ADD COLUMN IF NOT EXISTS venue_account_id UUID REFERENCES venue_accounts(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS key_check JSONB;

-- Read-only keys, apart from exchange_credentials, which every trading process
-- reads. Encrypted with the same key.
CREATE TABLE IF NOT EXISTS venue_account_keys (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL,
    account_id  UUID NOT NULL,
    purpose     TEXT NOT NULL DEFAULT 'read' CHECK (purpose = 'read'),
    title       TEXT NOT NULL,
    api_key     TEXT NOT NULL,
    api_secret  TEXT NOT NULL,
    passphrase  TEXT,
    key_check   JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- A key belongs to an account of the same user.
    FOREIGN KEY (account_id, user_id) REFERENCES venue_accounts (id, user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS venue_account_keys_account ON venue_account_keys (account_id);

CREATE TABLE IF NOT EXISTS venue_movements (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID NOT NULL,
    account_id   UUID NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('deposit', 'withdrawal', 'wallet', 'account')),
    venue_id     TEXT NOT NULL CHECK (venue_id <> ''),
    coin         TEXT NOT NULL,
    amount       DECIMAL NOT NULL CHECK (amount >= 0),
    from_wallet  TEXT NOT NULL DEFAULT '',
    to_wallet    TEXT NOT NULL DEFAULT '',
    fee          DECIMAL,
    fee_coin     TEXT NOT NULL DEFAULT '',
    chain        TEXT NOT NULL DEFAULT '',
    address      TEXT NOT NULL DEFAULT '',
    tag          TEXT NOT NULL DEFAULT '',
    tx_id        TEXT NOT NULL DEFAULT '',
    status       TEXT NOT NULL CHECK (status IN ('pending', 'done', 'failed')),
    venue_status TEXT NOT NULL DEFAULT '',
    occurred_at  TIMESTAMPTZ NOT NULL,
    raw          JSONB,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, kind, venue_id),
    FOREIGN KEY (account_id, user_id) REFERENCES venue_accounts (id, user_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS venue_movements_user_time ON venue_movements (user_id, occurred_at DESC);

-- The spans of each kind that were read whole. Spans that meet are joined, so
-- that two of them mean a gap.
CREATE TABLE IF NOT EXISTS venue_movement_spans (
    account_id UUID NOT NULL REFERENCES venue_accounts(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    from_at    TIMESTAMPTZ NOT NULL,
    to_at      TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (account_id, kind, from_at),
    CHECK (from_at < to_at)
);
