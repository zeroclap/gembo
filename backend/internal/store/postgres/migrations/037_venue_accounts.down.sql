DROP TABLE IF EXISTS venue_movement_spans;
DROP TABLE IF EXISTS venue_movements;
DROP TABLE IF EXISTS venue_account_keys;
ALTER TABLE exchange_credentials
    DROP COLUMN IF EXISTS key_check,
    DROP COLUMN IF EXISTS venue_account_id;
DROP TABLE IF EXISTS venue_accounts;
