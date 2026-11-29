-- +goose Up
-- One row per probe of the gorush gateway (admin parity contract item 15),
-- once a minute, pruned after 48 hours. The stats columns are NULL when
-- gorush's /api/stat/app could not be read; up is its /healthz answering 200.
CREATE TABLE gateway_probes (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  checked_at      INTEGER NOT NULL,
  up              BOOLEAN NOT NULL,
  busy_workers    INTEGER,
  queue_usage     INTEGER,
  ios_success     INTEGER,
  ios_error       INTEGER,
  android_success INTEGER,
  android_error   INTEGER
);
CREATE INDEX gateway_probes_checked_idx ON gateway_probes (checked_at);

-- +goose Down
DROP TABLE gateway_probes;
