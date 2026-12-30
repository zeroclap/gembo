ALTER TABLE notifier_status DROP COLUMN IF EXISTS delivery_backlog;
ALTER TABLE notifications DROP COLUMN IF EXISTS only_destination_id;
DROP TABLE IF EXISTS notification_deliveries;
DROP TABLE IF EXISTS notification_destinations;
