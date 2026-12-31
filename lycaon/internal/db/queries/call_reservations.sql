-- Path reservations held by agents for the duration of a call.

-- name: InsertCallReservation :execrows
INSERT INTO call_reservations (root_id, path, agent, session_id, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(root_id, path, agent) DO NOTHING;

-- name: GetCallReservationHolder :one
SELECT r.agent
FROM call_reservations r
WHERE r.root_id = sqlc.arg(root_id) AND r.path = sqlc.arg(path) AND r.agent != sqlc.arg(except_agent)
  -- A worker's earlier rounds hold for the worker, never against it.
  AND r.agent NOT IN (SELECT mine.job_id FROM worker_rounds mine
    JOIN worker_rounds own ON own.worker_id = mine.worker_id
    WHERE own.job_id = sqlc.arg(except_agent))
LIMIT 1;

-- name: DeleteCallReservation :execrows
DELETE FROM call_reservations WHERE session_id = ? AND agent = ? AND root_id = ? AND path = ?;

-- name: DeleteAgentCallReservations :exec
DELETE FROM call_reservations WHERE session_id = ? AND agent = ?;

-- name: ListActiveCallReservations :many
SELECT r.root_id, r.path, r.agent, w.workspace_root_id
FROM call_reservations r LEFT JOIN worker_jobs w ON w.id = r.agent
WHERE r.session_id = ? ORDER BY r.path, r.root_id, r.agent;
