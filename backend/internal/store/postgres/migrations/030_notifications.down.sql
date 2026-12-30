DROP TABLE IF EXISTS notifier_status;
DROP INDEX IF EXISTS idx_deal_events_unnotified;
ALTER TABLE deal_events DROP COLUMN IF EXISTS notified_at;
DROP TABLE IF EXISTS notifications;
DROP SEQUENCE IF EXISTS notification_numbers;
