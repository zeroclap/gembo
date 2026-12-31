-- What the operator says a move of money was for (issue #344). No venue knows
-- it, so reading a movement again leaves it.
ALTER TABLE venue_movements ADD COLUMN IF NOT EXISTS purpose TEXT NOT NULL DEFAULT '';
