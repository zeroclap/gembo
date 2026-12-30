-- An order that changes the size of a position that is already open leaves its
-- fill unapplied until the position is written with it (issue #362). A restart
-- in between finds it and applies it, once. Orders from before this, and those
-- of an older build, are applied by definition.
ALTER TABLE orders ADD COLUMN unapplied BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX orders_unapplied ON orders (created_at) WHERE unapplied;
