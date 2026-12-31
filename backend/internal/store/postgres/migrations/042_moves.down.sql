DROP TABLE IF EXISTS wallet_manager;
DROP TABLE IF EXISTS transfer_pauses;
DROP TABLE IF EXISTS transfer_limits;
DROP TABLE IF EXISTS transfer_events;
DROP TABLE IF EXISTS transfer_steps;
ALTER TABLE transfers
    DROP COLUMN IF EXISTS send_state,
    DROP COLUMN IF EXISTS send_reason,
    DROP COLUMN IF EXISTS approved_at,
    DROP COLUMN IF EXISTS approved_until,
    DROP COLUMN IF EXISTS reserved_at;
DROP TABLE IF EXISTS venue_transfer_keys;
ALTER TABLE venue_accounts DROP COLUMN IF EXISTS venue_name;
ALTER TABLE users DROP COLUMN IF EXISTS can_move_funds;
