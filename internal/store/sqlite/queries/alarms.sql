-- name: CreateAlarm :one
INSERT INTO alarms (
  region_id, token, api_version, user_push_id, operating_system, apns_sandbox,
  stop_id, trip_id, service_date, vehicle_id, stop_sequence,
  seconds_before, message, created_at, updated_at
) VALUES (
  @region_id, @token, @api_version, @user_push_id, @operating_system, @apns_sandbox,
  @stop_id, @trip_id, @service_date, @vehicle_id, @stop_sequence,
  @seconds_before, @message, @now, @now
)
RETURNING *;

-- name: FindV1Alarm :one
SELECT * FROM alarms
WHERE api_version = 1 AND region_id = @region_id AND user_push_id = @user_push_id
  AND trip_id = @trip_id AND stop_id = @stop_id AND service_date = @service_date;

-- name: DeleteAlarmByToken :execrows
DELETE FROM alarms WHERE region_id = @region_id AND token = @token;

-- name: DeleteAlarmByID :execrows
DELETE FROM alarms WHERE id = @id;

-- name: ListAlarms :many
SELECT * FROM alarms ORDER BY id;

-- ListDueAlarms is unindexed: fire-then-delete, the 3-strike reaper, the
-- age bound and the per-device cap keep the table small, so a scan per
-- minute is cheaper than maintaining an index on a column every deferral
-- rewrites. It is ordered and LIMITed so one sweep's work is bounded even
-- when those do not hold (longest-due first).

-- name: ListDueAlarms :many
SELECT * FROM alarms WHERE check_after <= @now
ORDER BY check_after, id
LIMIT @max_rows;

-- name: CountAlarmsByUserPushID :one
SELECT COUNT(*) FROM alarms WHERE user_push_id = @user_push_id;

-- name: DeferAlarm :exec
UPDATE alarms SET check_after = @check_after WHERE id = @id;

-- RecordAlarmFailure and ResetAlarmFailures use SQLite's own unixepoch(),
-- not a bound @now, because alarms.Repository's RecordFailure/ResetFailures
-- methods take no now time.Time parameter (Task 7's interface, fixed) -- the
-- scheduler calls these mid-sweep with no caller-supplied clock to thread
-- through. Reading the engine's own clock here keeps the repo-wide
-- "no time.Now() outside cmd/" rule intact: it is SQLite's clock, not Go's.

-- name: RecordAlarmFailure :one
UPDATE alarms SET failure_count = failure_count + 1, updated_at = unixepoch()
WHERE id = @id
RETURNING failure_count;

-- name: ResetAlarmFailures :exec
UPDATE alarms SET failure_count = 0, updated_at = unixepoch()
WHERE id = @id AND failure_count <> 0;

-- name: ListAlarmsByRegion :many
SELECT * FROM alarms WHERE region_id = @region_id ORDER BY id;

-- name: GetAlarmInRegion :one
SELECT * FROM alarms WHERE id = @id AND region_id = @region_id;

-- ListAlarmsByRegionPage is the admin list's bounded page (SC-21): ids
-- strictly after after_id, oldest first.

-- name: ListAlarmsByRegionPage :many
SELECT * FROM alarms WHERE region_id = sqlc.arg(region_id)
  AND CASE CAST(sqlc.arg(queue_state) AS TEXT)
      WHEN 'due' THEN check_after <= sqlc.arg(observed_at)
      WHEN 'deferred' THEN check_after > sqlc.arg(observed_at)
      WHEN 'failing' THEN failure_count > 0
      ELSE TRUE
  END
  AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT @max_rows;

-- The admin list's total and offset pages. Oldest first by id is the
-- default (the cursor order); the newest-first variant serves the console's
-- "latest scheduled alarms" view.

-- name: CountAlarmsByRegion :one
SELECT COUNT(*) FROM alarms WHERE region_id = sqlc.arg(region_id)
  AND CASE CAST(sqlc.arg(queue_state) AS TEXT)
      WHEN 'due' THEN check_after <= sqlc.arg(observed_at)
      WHEN 'deferred' THEN check_after > sqlc.arg(observed_at)
      WHEN 'failing' THEN failure_count > 0
      ELSE TRUE
  END;

-- name: AlarmQueueSummary :one
SELECT COUNT(*) AS total,
       CAST(COALESCE(SUM(CASE WHEN check_after <= sqlc.arg(observed_at) THEN 1 ELSE 0 END), 0) AS INTEGER) AS due,
       CAST(COALESCE(SUM(CASE WHEN failure_count > 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS failing,
       CAST(COALESCE(MIN(CASE WHEN check_after > sqlc.arg(observed_at) THEN check_after END), 0) AS INTEGER) AS next_deferred_check
FROM alarms
WHERE region_id = sqlc.arg(region_id);

-- name: ListAlarmsByRegionOffset :many
SELECT * FROM alarms WHERE region_id = sqlc.arg(region_id)
  AND CASE CAST(sqlc.arg(queue_state) AS TEXT)
      WHEN 'due' THEN check_after <= sqlc.arg(observed_at)
      WHEN 'deferred' THEN check_after > sqlc.arg(observed_at)
      WHEN 'failing' THEN failure_count > 0
      ELSE TRUE
  END
ORDER BY id
LIMIT @max_rows OFFSET @skip_rows;

-- name: ListAlarmsByRegionOffsetNewest :many
SELECT * FROM alarms WHERE region_id = sqlc.arg(region_id)
  AND CASE CAST(sqlc.arg(queue_state) AS TEXT)
      WHEN 'due' THEN check_after <= sqlc.arg(observed_at)
      WHEN 'deferred' THEN check_after > sqlc.arg(observed_at)
      WHEN 'failing' THEN failure_count > 0
      ELSE TRUE
  END
ORDER BY created_at DESC, id DESC
LIMIT @max_rows OFFSET @skip_rows;
