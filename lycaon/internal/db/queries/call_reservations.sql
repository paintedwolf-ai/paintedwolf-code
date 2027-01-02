-- Path reservations held by workers. A reservation ends with the call that
-- changed nothing under it. Otherwise it lasts as long as the worker's changes
-- can land.

-- name: InsertCallReservation :execrows
INSERT INTO call_reservations (root_id, path, agent, session_id, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(root_id, path, agent) DO NOTHING;

-- name: GetCallReservationHolder :one
-- A folder and everything below it hold against each other.
SELECT r.agent, r.path, CAST(r.path = sqlc.arg(path) AS INTEGER) AS same_path
FROM call_reservations r
WHERE r.root_id = sqlc.arg(root_id) AND r.agent != sqlc.arg(except_agent)
  AND (r.path = sqlc.arg(path)
    OR substr(r.path, 1, length(sqlc.arg(path)) + 1) = sqlc.arg(path) || '/'
    OR substr(sqlc.arg(path), 1, length(r.path) + 1) = r.path || '/')
  -- A worker's earlier rounds hold for the worker, never against it.
  AND r.agent NOT IN (SELECT mine.job_id FROM worker_rounds mine
    JOIN worker_rounds own ON own.worker_id = mine.worker_id
    WHERE own.job_id = sqlc.arg(except_agent))
ORDER BY same_path DESC, r.path, r.agent
LIMIT 1;

-- name: DeleteCallReservation :execrows
DELETE FROM call_reservations WHERE session_id = ? AND agent = ? AND root_id = ? AND path = ?;

-- name: DeleteAgentCallReservations :exec
DELETE FROM call_reservations WHERE session_id = ? AND agent = ?;

-- MoveCallReservations gives the next round of a worker what an earlier one holds.
-- name: MoveCallReservations :exec
INSERT INTO call_reservations (root_id, path, agent, session_id, created_at)
SELECT r.root_id, r.path, CAST(sqlc.arg(to_agent) AS TEXT), r.session_id, r.created_at
FROM call_reservations r WHERE r.agent = sqlc.arg(from_agent)
ON CONFLICT(root_id, path, agent) DO NOTHING;

-- name: ListActiveCallReservations :many
SELECT r.root_id, r.path, r.agent, w.workspace_root_id
FROM call_reservations r LEFT JOIN worker_jobs w ON w.id = r.agent
WHERE r.session_id = ? ORDER BY r.path, r.root_id, r.agent;
