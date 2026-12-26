-- name: InsertGatewayProbe :exec
INSERT INTO gateway_probes (
  checked_at, up, busy_workers, queue_usage, ios_success, ios_error, android_success, android_error
) VALUES (
  sqlc.arg(checked_at), sqlc.arg(up), sqlc.arg(busy_workers), sqlc.arg(queue_usage),
  sqlc.arg(ios_success), sqlc.arg(ios_error), sqlc.arg(android_success), sqlc.arg(android_error)
);

-- name: LatestGatewayProbe :one
SELECT * FROM gateway_probes WHERE checked_at <= sqlc.arg(through) ORDER BY checked_at DESC, id DESC LIMIT 1;

-- name: GatewayUptime :one
SELECT CAST(COALESCE(SUM(CASE WHEN up THEN 1 ELSE 0 END), 0) AS INTEGER) AS up_count, COUNT(*) AS total
FROM gateway_probes WHERE checked_at >= sqlc.arg(since) AND checked_at <= sqlc.arg(through);

-- name: GatewayAvailability :many
SELECT CAST((checked_at - CAST(sqlc.arg(anchor) AS INTEGER)) / sqlc.arg(step_seconds) AS INTEGER) AS bucket_index,
       CAST(SUM(CASE WHEN up THEN 1 ELSE 0 END) AS INTEGER) AS up_count,
       COUNT(*) AS total
FROM gateway_probes
WHERE checked_at >= sqlc.arg(since) AND checked_at < sqlc.arg(until)
GROUP BY bucket_index;

-- name: PruneGatewayProbes :execrows
DELETE FROM gateway_probes WHERE checked_at < sqlc.arg(cutoff);
