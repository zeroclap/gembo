-- When a leg of a position last grew (issue #362). A position read taken before
-- that says what the venue held before the fill, and must not be taken for a
-- leg that lost contracts.
ALTER TABLE positions ADD COLUMN last_fill_at TIMESTAMPTZ;
