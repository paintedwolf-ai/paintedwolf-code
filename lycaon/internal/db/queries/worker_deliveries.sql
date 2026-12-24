-- name: InsertWorkerDelivery :execrows
INSERT INTO worker_deliveries (job_id, report_json, tool_call_id, accepted_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(job_id) DO NOTHING;

-- name: GetWorkerDelivery :one
SELECT job_id, report_json, tool_call_id, source_revision, source_root_digest, accepted_at
FROM worker_deliveries
WHERE job_id = ?;

-- name: SealWorkerDelivery :exec
UPDATE worker_deliveries
SET source_revision = sqlc.arg(source_revision), source_root_digest = sqlc.arg(source_root_digest)
WHERE job_id = sqlc.arg(job_id) AND source_revision = '';
