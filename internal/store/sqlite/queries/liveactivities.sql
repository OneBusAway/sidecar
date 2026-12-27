-- name: InsertLiveActivity :one
INSERT INTO live_activities (
  region_id, token, activity_id, push_token, apns_sandbox,
  stop_id, route_short_name, route_id, trip_headsign, trip_id, service_date, vehicle_id, stop_sequence,
  expires_at, created_at, updated_at
) VALUES (
  @region_id, @token, @activity_id, @push_token, @apns_sandbox,
  @stop_id, @route_short_name, @route_id, @trip_headsign, @trip_id, @service_date, @vehicle_id, @stop_sequence,
  @expires_at, @now, @now
)
RETURNING *;

-- UpdateLiveActivityRegistration rewrites only the registration fields of an
-- active row (design spec section 2.1): token, expires_at, last_content_state,
-- last_pushed_at and consecutive_failures are deliberately untouched.
-- Expired rows (expires_at <= @now) do not match here; the 8-hour expiry is
-- hard, so Upsert must not extend or replace an expired row. revision is bumped
-- so an in-flight sweep's DeleteLiveActivityByID, RecordLiveActivityFailure,
-- ResetLiveActivityFailures, and RecordLiveActivityPush -- all of which
-- compare on it -- cannot affect a refreshed registration. It is a
-- re-registration counter, deliberately NOT a write counter: the sweep's own
-- writes must not bump it, or the sweep could never delete or update the rows
-- it just listed.

-- name: UpdateLiveActivityRegistration :one
UPDATE live_activities SET
  push_token = @push_token, apns_sandbox = @apns_sandbox,
  stop_id = @stop_id, route_short_name = @route_short_name, route_id = @route_id, trip_headsign = @trip_headsign,
  trip_id = @trip_id, service_date = @service_date, vehicle_id = @vehicle_id, stop_sequence = @stop_sequence,
  revision = revision + 1, updated_at = @now
WHERE region_id = @region_id AND activity_id = @activity_id AND expires_at > @now
RETURNING *;

-- name: DeleteLiveActivityByToken :execrows
DELETE FROM live_activities WHERE region_id = @region_id AND token = @token;

-- DeleteLiveActivityByID is a compare-and-delete: the row is removed only if
-- its revision still matches the one the caller listed.

-- name: DeleteLiveActivityByID :execrows
DELETE FROM live_activities WHERE id = @id AND revision = @revision;

-- name: DeleteLiveActivitiesByPushToken :execrows
DELETE FROM live_activities WHERE push_token = @push_token;

-- name: ListLiveActivities :many
SELECT * FROM live_activities ORDER BY id;

-- name: GetLiveActivityRevision :one
SELECT revision FROM live_activities WHERE id = @id;

-- RecordLiveActivityFailure and ResetLiveActivityFailures compare on revision
-- (the re-registration counter bumped by Upsert) so an in-flight sweep cannot
-- count a failure against or clear failures on a refreshed registration. They
-- stamp updated_at with SQLite's own unixepoch(): the repository methods take
-- no now (same reasoning as queries/alarms.sql).

-- name: RecordLiveActivityFailure :one
UPDATE live_activities SET consecutive_failures = consecutive_failures + 1, updated_at = unixepoch()
WHERE id = @id AND revision = @revision
RETURNING consecutive_failures;

-- name: ResetLiveActivityFailures :exec
UPDATE live_activities SET consecutive_failures = 0, updated_at = unixepoch()
WHERE id = @id AND revision = @revision AND consecutive_failures <> 0;

-- RecordLiveActivityPush compares on revision (the re-registration counter
-- bumped by Upsert) so an in-flight sweep cannot overwrite pushed state for a
-- refreshed registration.

-- name: RecordLiveActivityPush :execrows
UPDATE live_activities SET last_content_state = @last_content_state, last_pushed_at = @pushed_at, updated_at = @pushed_at
WHERE id = @id AND revision = @revision;

-- LiveActivityUsage feeds the registration caps (SC-03): table-wide and
-- per-region active row counts, distinct stops in the region, active rows
-- on this push token and on this stop, and whether (region, activity_id)
-- already has an active row and on which stop. Rows with expires_at <= now
-- are excluded so expired, unreaped rows do not count against active caps.
-- One round trip; the counts are a soft cap, so a race between this read
-- and the insert can overshoot by the concurrency.

-- name: LiveActivityUsage :one
SELECT
  (SELECT COUNT(*) FROM live_activities AS t WHERE t.expires_at > sqlc.arg(now)) AS total,
  (SELECT COUNT(*) FROM live_activities AS r WHERE r.region_id = sqlc.arg(region_id) AND r.expires_at > sqlc.arg(now)) AS in_region,
  (SELECT COUNT(DISTINCT s.stop_id) FROM live_activities AS s WHERE s.region_id = sqlc.arg(region_id) AND s.expires_at > sqlc.arg(now)) AS stops_in_region,
  (SELECT COUNT(*) FROM live_activities AS p WHERE p.push_token = sqlc.arg(push_token) AND p.expires_at > sqlc.arg(now)) AS for_push_token,
  (SELECT COUNT(*) FROM live_activities AS o WHERE o.region_id = sqlc.arg(region_id) AND o.stop_id = sqlc.arg(stop_id) AND o.expires_at > sqlc.arg(now)) AS on_stop,
  (SELECT COALESCE(MAX(e.stop_id), '') FROM live_activities AS e WHERE e.region_id = sqlc.arg(region_id) AND e.activity_id = sqlc.arg(activity_id) AND e.expires_at > sqlc.arg(now)) AS existing_stop_id,
  (SELECT COUNT(*) FROM live_activities AS x WHERE x.region_id = sqlc.arg(region_id) AND x.activity_id = sqlc.arg(activity_id) AND x.expires_at > sqlc.arg(now)) AS existing;

-- LiveActivitySnapshot counts one region's unexpired rows for the admin
-- console, in one statement so every split shares one snapshot. Stale is a
-- row whose last push -- or, before its first, its registration -- is older
-- than stale_before: a row registered seconds ago is not yet overdue.

-- name: LiveActivitySnapshot :one
SELECT
  COUNT(*) AS active,
  CAST(COALESCE(SUM(CASE WHEN COALESCE(last_pushed_at, created_at) < sqlc.arg(stale_before) THEN 1 ELSE 0 END), 0) AS INTEGER) AS stale,
  CAST(COALESCE(SUM(CASE WHEN consecutive_failures > 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS failing,
  CAST(COALESCE(SUM(CASE WHEN apns_sandbox THEN 1 ELSE 0 END), 0) AS INTEGER) AS sandbox
FROM live_activities
WHERE region_id = sqlc.arg(region_id) AND expires_at > sqlc.arg(now);

-- name: CountMatchingLiveActivities :one
SELECT COUNT(*) FROM live_activities
WHERE region_id = sqlc.arg(region_id) AND expires_at > sqlc.arg(now)
  AND (length(CAST(sqlc.arg(activity_state) AS TEXT)) = 0
       OR (CAST(sqlc.arg(activity_state) AS TEXT) = 'stale'
           AND COALESCE(last_pushed_at, created_at) < sqlc.arg(stale_before))
       OR (CAST(sqlc.arg(activity_state) AS TEXT) = 'failing'
           AND consecutive_failures > 0))
  AND (CAST(sqlc.narg(apns_sandbox) AS BOOLEAN) IS NULL
       OR apns_sandbox = CAST(sqlc.narg(apns_sandbox) AS BOOLEAN));

-- name: ListActiveLiveActivities :many
SELECT * FROM live_activities
WHERE region_id = sqlc.arg(region_id) AND expires_at > sqlc.arg(now)
  AND (length(CAST(sqlc.arg(activity_state) AS TEXT)) = 0
       OR (CAST(sqlc.arg(activity_state) AS TEXT) = 'stale'
           AND COALESCE(last_pushed_at, created_at) < sqlc.arg(stale_before))
       OR (CAST(sqlc.arg(activity_state) AS TEXT) = 'failing'
           AND consecutive_failures > 0))
  AND (CAST(sqlc.narg(apns_sandbox) AS BOOLEAN) IS NULL
       OR apns_sandbox = CAST(sqlc.narg(apns_sandbox) AS BOOLEAN))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max_rows) OFFSET sqlc.arg(skip_rows);

-- name: GetLiveActivityByActivity :one
SELECT * FROM live_activities WHERE region_id = @region_id AND activity_id = @activity_id;
