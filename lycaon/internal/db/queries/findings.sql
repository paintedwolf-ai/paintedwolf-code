-- Worker findings surfaced to the coordinator.

-- name: InsertFinding :execrows
INSERT INTO findings (session_id, agent, summary, ref, body, created_at)
SELECT ?1, ?2, ?3, ?4, ?5, ?6
WHERE NOT EXISTS (
  SELECT 1 FROM findings WHERE session_id = ?1
    AND agent = ?2 AND summary = ?3 AND ref = ?4 AND body = ?5
);

-- name: ListFindingsAfterID :many
SELECT id, agent, summary, ref, body, created_at FROM findings
WHERE session_id = ? AND id > ?
  AND (sqlc.arg(exclude_agent) = '' OR agent != sqlc.arg(exclude_agent))
ORDER BY id
LIMIT sqlc.arg(page_limit);

-- name: ListFindingsSinceAfterID :many
SELECT id, agent, summary, ref, body, created_at FROM findings
WHERE session_id = ? AND created_at > ? AND id > ?
  AND (sqlc.arg(exclude_agent) = '' OR agent != sqlc.arg(exclude_agent))
ORDER BY id
LIMIT sqlc.arg(page_limit);

-- name: ListRecentFindings :many
SELECT id, agent, summary, ref, body, created_at FROM findings
WHERE session_id = ?
ORDER BY id DESC
LIMIT ?;

-- name: GetFinding :one
SELECT id, agent, summary, ref, body, created_at FROM findings
WHERE session_id = ? AND id = ?;

-- name: LatestWorkerFindingDelivery :one
SELECT cursor, notes_json FROM worker_finding_delivery WHERE worker_job_id = ?;

-- name: RecordWorkerFindingDelivery :exec
INSERT INTO worker_finding_delivery(worker_job_id, response_id, cursor, notes_json)
VALUES (?, ?, ?, ?)
ON CONFLICT(worker_job_id) DO UPDATE SET
  response_id = excluded.response_id, cursor = excluded.cursor, notes_json = excluded.notes_json
WHERE excluded.cursor > worker_finding_delivery.cursor
  AND excluded.response_id != worker_finding_delivery.response_id;

-- name: FindFindingID :one
SELECT id FROM findings
WHERE session_id = ? AND agent = ? AND summary = ? AND ref = ? AND body = ?
ORDER BY id ASC LIMIT 1;

-- name: InsertFindingRow :one
INSERT INTO findings (session_id, agent, summary, ref, body, created_at)
VALUES (?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetFindingBatchReceipt :one
SELECT input_digest, response_json FROM command_invocations WHERE operation_id = ?;

-- name: InsertFindingBatchReceipt :exec
INSERT INTO command_invocations (operation_id, input_digest, response_json, created_at)
VALUES (?, ?, ?, ?);

-- name: ListSharedFindings :many
-- One page of a session's findings in order, with the state of the reader's
-- side. read_state is empty for a finding not addressed to that session.
SELECT f.id, f.worker_id, f.summary, f.ref, f.created_at,
    CAST(f.body != '' AS INTEGER) AS has_body,
    CAST(CASE WHEN CAST(sqlc.arg(with_body) AS INTEGER) != 0 THEN f.body ELSE '' END AS TEXT) AS body,
    CAST(COALESCE(a.read_state, '') AS TEXT) AS read_state,
    CAST(COALESCE(a.read_at, '') AS TEXT) AS read_at
FROM published_findings f
LEFT JOIN finding_addressees a ON a.finding_id = f.id AND a.reader_session_id = sqlc.arg(reader_session_id)
WHERE f.session_id = sqlc.arg(session_id) AND f.id > sqlc.arg(after_id)
  AND (CAST(sqlc.arg(only_id) AS INTEGER) = 0 OR f.id = sqlc.arg(only_id))
ORDER BY f.id
LIMIT sqlc.arg(page_limit);

-- name: CountAddressedFindings :one
SELECT COUNT(*) AS addressed,
    CAST(COALESCE(SUM(read_state = 'unread'), 0) AS INTEGER) AS unread
FROM finding_addressees WHERE reader_session_id = ?;

-- name: ListFindingAddressees :many
SELECT finding_id, worker_id, read_state, read_at FROM finding_addressees
WHERE session_id = ? AND finding_id >= sqlc.arg(first_id)
ORDER BY finding_id, worker_id;

-- name: InsertSharedFindingRead :execrows
INSERT INTO shared_finding_reads (finding_id, reader_session_id, read_at, source, ref)
SELECT a.finding_id, a.reader_session_id, sqlc.arg(read_at), sqlc.arg(source), sqlc.arg(ref)
FROM finding_addressees a
WHERE a.finding_id = sqlc.arg(finding_id) AND a.reader_session_id = sqlc.arg(reader_session_id) AND a.read_state != 'read';

-- name: InsertSharedFindingBlock :execrows
INSERT INTO shared_finding_blocks (finding_id, reader_session_id, reason, at)
SELECT a.finding_id, a.reader_session_id, sqlc.arg(reason), sqlc.arg(at)
FROM finding_addressees a
WHERE a.finding_id = sqlc.arg(finding_id) AND a.reader_session_id = sqlc.arg(reader_session_id) AND a.read_state = 'unread';
