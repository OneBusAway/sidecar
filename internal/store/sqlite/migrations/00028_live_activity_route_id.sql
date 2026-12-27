-- +goose Up
-- Registration requests before this migration identify a route by short name.
ALTER TABLE live_activities ADD COLUMN route_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE live_activities DROP COLUMN route_id;
