-- +goose Up
-- require_stop_id_in_response (OBACloud parity): when set, the rider create
-- refuses a response without a stop_identifier. Existing surveys never had
-- the requirement, so the default false keeps every row's behaviour.
ALTER TABLE surveys ADD COLUMN require_stop_id_in_response BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE surveys DROP COLUMN require_stop_id_in_response;
