-- Comments in this file must stay ASCII-only (see pushregs.sql). Filters
-- are spelled as OR comparisons, never a parameter inside IN (...).

-- name: InsertPushDelivery :exec
INSERT INTO push_deliveries (
  region_id, kind, platform, status, error_message, notif_id, alert_push_id,
  token_suffix, token_sha256, created_at, updated_at
) VALUES (
  sqlc.arg(region_id), CAST(sqlc.arg(kind) AS TEXT), CAST(sqlc.arg(platform) AS TEXT), sqlc.arg(status), sqlc.arg(error_message),
  sqlc.arg(notif_id), sqlc.arg(alert_push_id), sqlc.arg(token_suffix), sqlc.arg(token_sha256),
  sqlc.arg(now), sqlc.arg(now)
);

-- name: MarkPushDeliveryFailedByNotifID :execrows
-- Only a submitted row flips: a late or repeated bounce never overwrites a
-- row that already failed, and an errored send was never accepted.
UPDATE push_deliveries SET status = 'failed', error_message = sqlc.arg(reason), updated_at = sqlc.arg(now)
WHERE notif_id = sqlc.arg(notif_id) AND status = 'submitted';

-- name: MarkPushDeliveryFailedByAlertToken :execrows
-- The newest submitted row for the push and token: a resumed page can send
-- one token twice, and one bounce describes one send.
UPDATE push_deliveries SET status = 'failed', error_message = sqlc.arg(reason), updated_at = sqlc.arg(now)
WHERE id = (
  SELECT d.id FROM push_deliveries AS d
  WHERE d.alert_push_id = sqlc.arg(alert_push_id) AND d.token_sha256 = sqlc.arg(token_sha256)
    AND d.status = 'submitted'
  ORDER BY d.id DESC LIMIT 1
);

-- name: PrunePushDeliveries :execrows
DELETE FROM push_deliveries WHERE created_at < sqlc.arg(cutoff);

-- name: PushDeliveryBuckets :many
SELECT CAST(created_at / sqlc.arg(step) AS INTEGER) AS bucket, platform, kind, status, COUNT(*) AS n
FROM push_deliveries
WHERE region_id = sqlc.arg(region_id) AND created_at >= sqlc.arg(since) AND created_at <= sqlc.arg(until)
GROUP BY bucket, platform, kind, status
ORDER BY bucket, platform, kind, status;

-- name: PushDeliveryTopReasons :many
SELECT CAST(COALESCE(NULLIF(error_message, ''), status) AS TEXT) AS reason, COUNT(*) AS n
FROM push_deliveries
WHERE region_id = sqlc.arg(region_id) AND created_at >= sqlc.arg(since) AND created_at <= sqlc.arg(until)
  AND (status = 'failed' OR status = 'errored')
  AND (NOT CAST(sqlc.arg(live_only) AS BOOLEAN) OR kind = 'live_activity_update' OR kind = 'live_activity_end')
GROUP BY reason
ORDER BY n DESC, reason
LIMIT sqlc.arg(max_rows);

-- name: ListPushDeliveries :many
-- The failure log. status_filter is empty (any), undelivered, or one status; q is
-- a case-insensitive substring of error_message or token_suffix (instr, so
-- LIKE metacharacters in q are literal).
SELECT * FROM push_deliveries
WHERE region_id = sqlc.arg(region_id)
  AND (CAST(sqlc.arg(status_filter) AS TEXT) = '' OR status = CAST(sqlc.arg(status_filter) AS TEXT)
       OR (CAST(sqlc.arg(status_filter) AS TEXT) = 'undelivered' AND (status = 'failed' OR status = 'errored')))
  AND (CAST(sqlc.arg(platform) AS TEXT) = '' OR platform = CAST(sqlc.arg(platform) AS TEXT))
  AND (CAST(sqlc.arg(kind) AS TEXT) = '' OR kind = CAST(sqlc.arg(kind) AS TEXT))
  AND (CAST(sqlc.arg(q) AS TEXT) = '' OR instr(lower(error_message), lower(CAST(sqlc.arg(q) AS TEXT))) > 0
       OR instr(lower(token_suffix), lower(CAST(sqlc.arg(q) AS TEXT))) > 0)
  AND created_at >= sqlc.arg(since) AND created_at <= sqlc.arg(until)
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max_rows) OFFSET sqlc.arg(skip_rows);

-- name: CountPushDeliveries :one
SELECT COUNT(*) FROM push_deliveries
WHERE region_id = sqlc.arg(region_id)
  AND (CAST(sqlc.arg(status_filter) AS TEXT) = '' OR status = CAST(sqlc.arg(status_filter) AS TEXT)
       OR (CAST(sqlc.arg(status_filter) AS TEXT) = 'undelivered' AND (status = 'failed' OR status = 'errored')))
  AND (CAST(sqlc.arg(platform) AS TEXT) = '' OR platform = CAST(sqlc.arg(platform) AS TEXT))
  AND (CAST(sqlc.arg(kind) AS TEXT) = '' OR kind = CAST(sqlc.arg(kind) AS TEXT))
  AND (CAST(sqlc.arg(q) AS TEXT) = '' OR instr(lower(error_message), lower(CAST(sqlc.arg(q) AS TEXT))) > 0
       OR instr(lower(token_suffix), lower(CAST(sqlc.arg(q) AS TEXT))) > 0)
  AND created_at >= sqlc.arg(since) AND created_at <= sqlc.arg(until);
