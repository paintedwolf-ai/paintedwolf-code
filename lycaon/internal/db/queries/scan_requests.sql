-- Scans that a session asked for. A row is stored before its scan starts.

-- name: InsertScanRequest :exec
INSERT INTO scan_requests (id, session_id, categories_json, paths_json, start_json, selection_fault, created_at)
VALUES (sqlc.arg(id), sqlc.arg(session_id), sqlc.arg(categories_json), sqlc.narg(paths_json), sqlc.arg(start_json), sqlc.arg(selection_fault), sqlc.arg(created_at));

-- name: GetScanRequest :one
SELECT id, session_id, categories_json, paths_json, start_json, state, pass_id, scan_ids_json, selection_fault, error, created_at FROM scan_requests WHERE id = sqlc.arg(id);

-- name: ListSessionScanRequests :many
SELECT id, session_id, categories_json, paths_json, start_json, state, pass_id, scan_ids_json, selection_fault, error, created_at FROM scan_requests
WHERE session_id = sqlc.arg(session_id)
  AND (CAST(sqlc.arg(request_id) AS TEXT) = '' OR id = CAST(sqlc.arg(request_id) AS TEXT))
ORDER BY created_at, id;

-- name: ListUnstartedScanRequests :many
SELECT id FROM scan_requests WHERE state = 'requested' ORDER BY created_at, id;

-- name: StartScanRequestAsPass :exec
UPDATE scan_requests SET state = 'started', pass_id = sqlc.arg(pass_id)
WHERE id = sqlc.arg(id) AND state = 'requested';

-- name: StartScanRequestAsScans :exec
UPDATE scan_requests SET state = 'started', scan_ids_json = sqlc.arg(scan_ids_json)
WHERE id = sqlc.arg(id) AND state = 'requested';

-- name: FailScanRequest :exec
UPDATE scan_requests SET state = 'failed', error = sqlc.arg(error), scan_ids_json = sqlc.arg(scan_ids_json)
WHERE id = sqlc.arg(id) AND state = 'requested';

-- name: GetScanSuccession :one
SELECT status, replacement_scan_id FROM code_scans WHERE id = sqlc.arg(id);
