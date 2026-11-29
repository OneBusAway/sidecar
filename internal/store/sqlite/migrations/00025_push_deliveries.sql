-- +goose Up
-- One row per device push attempt (admin parity contract section C): the
-- source of the admin push console's delivery numbers. No device token is
-- stored: token_suffix is the last few characters, for display, and
-- token_sha256 (alert rows only) is the key the feedback webhook matches a
-- bounce on, never read back out. Rows are pruned after 30 days.
CREATE TABLE push_deliveries (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  region_id     INTEGER NOT NULL REFERENCES regions(id) ON DELETE CASCADE,
  kind          TEXT    NOT NULL
    CHECK (kind IN ('alarm', 'live_activity_update', 'live_activity_end', 'alert')),
  platform      TEXT    NOT NULL CHECK (platform IN ('ios', 'android', 'unknown')),
  status        TEXT    NOT NULL CHECK (status IN ('submitted', 'failed', 'errored')),
  error_message TEXT    NOT NULL DEFAULT '',
  -- Unique when set: alarm and Live Activity pushes each carry their own.
  -- Alert rows share their batch's notif_id, so store none.
  notif_id      TEXT,
  -- A delivery outlives the push it belonged to (pushes cascade with their
  -- alert); the history stays, unlinked.
  alert_push_id INTEGER REFERENCES alert_pushes(id) ON DELETE SET NULL,
  token_suffix  TEXT    NOT NULL DEFAULT '',
  token_sha256  TEXT    NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);
CREATE UNIQUE INDEX push_deliveries_notif_idx ON push_deliveries (notif_id) WHERE notif_id IS NOT NULL;
CREATE INDEX push_deliveries_region_created_idx ON push_deliveries (region_id, created_at);
CREATE INDEX push_deliveries_alert_push_idx ON push_deliveries (alert_push_id, token_sha256) WHERE alert_push_id IS NOT NULL;
CREATE INDEX push_deliveries_created_idx ON push_deliveries (created_at);

-- +goose Down
DROP TABLE push_deliveries;
