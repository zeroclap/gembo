-- The platform halt is staff's, and every halt is kept (issue #398).

-- The staff right. It is filled from can_resume, which stays in the schema for
-- one release so that the release before this one still works.
ALTER TABLE users ADD COLUMN IF NOT EXISTS is_staff BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE users SET is_staff = TRUE WHERE can_resume;

-- One row a halt. order_guard is still what holds orders back; this is what each
-- halt was. A release before this one does not write it.
CREATE TABLE IF NOT EXISTS platform_halts (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind          TEXT NOT NULL CHECK (kind IN ('maintenance', 'incident')),
    source        TEXT NOT NULL CHECK (source IN ('staff', 'guard', 'unknown')),
    message       TEXT NOT NULL,
    note          TEXT NOT NULL DEFAULT '',
    expected_back TIMESTAMPTZ,
    started_at    TIMESTAMPTZ NOT NULL,
    started_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_at    TIMESTAMPTZ NOT NULL,
    updated_by    UUID REFERENCES users(id) ON DELETE SET NULL,
    ended_at      TIMESTAMPTZ,
    ended_by      UUID REFERENCES users(id) ON DELETE SET NULL
);
-- The platform is halted once at a time.
CREATE UNIQUE INDEX IF NOT EXISTS platform_halts_open ON platform_halts ((TRUE)) WHERE ended_at IS NULL;
CREATE INDEX IF NOT EXISTS platform_halts_started ON platform_halts (started_at DESC);
