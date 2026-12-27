-- +goose Up
-- The existing survey-id index leaves every page sorting its remaining rows.
-- SQLite's rowid is the final index key, so this index also orders equal
-- creation timestamps by the response's INTEGER PRIMARY KEY.
CREATE INDEX survey_responses_page_idx ON survey_responses (survey_id, created_at);
DROP INDEX survey_responses_survey_idx;

-- +goose Down
CREATE INDEX survey_responses_survey_idx ON survey_responses (survey_id);
DROP INDEX survey_responses_page_idx;
