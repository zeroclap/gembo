-- Who may clear the order guard's kill switch; any user may set it. The users
-- that exist keep the right, and a new one has it only when it is granted.
ALTER TABLE users ADD COLUMN can_resume BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE users ALTER COLUMN can_resume SET DEFAULT FALSE;
