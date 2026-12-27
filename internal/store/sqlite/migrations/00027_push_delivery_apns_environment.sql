-- +goose Up
-- A pre-migration row has no evidence of which APNs environment was used.
ALTER TABLE push_deliveries ADD COLUMN apns_environment TEXT NOT NULL DEFAULT ''
  CHECK (apns_environment = '' OR (platform = 'ios' AND apns_environment IN ('production', 'sandbox')));

-- +goose Down
ALTER TABLE push_deliveries DROP COLUMN apns_environment;
