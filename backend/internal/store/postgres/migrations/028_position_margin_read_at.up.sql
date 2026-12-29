-- When each leg's margin figures were last read from its venue (issue #352).
-- Nullable, so the release before this one keeps working.
ALTER TABLE positions ADD COLUMN IF NOT EXISTS long_margin_read_at TIMESTAMPTZ;
ALTER TABLE positions ADD COLUMN IF NOT EXISTS short_margin_read_at TIMESTAMPTZ;
