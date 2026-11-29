-- +goose Up
-- Translation provenance (OBACloud parity): who produced each translation
-- row's text -- 'machine' or 'edited' (a person) -- and when. Rows written
-- before this column existed stay NULL on both: the sidecar never recorded
-- it, so the admin API reports them as unknown rather than guessing.
ALTER TABLE alert_translations ADD COLUMN status TEXT
  CHECK (status IS NULL OR status IN ('machine', 'edited'));
ALTER TABLE alert_translations ADD COLUMN translated_at INTEGER;

-- +goose Down
ALTER TABLE alert_translations DROP COLUMN translated_at;
ALTER TABLE alert_translations DROP COLUMN status;
