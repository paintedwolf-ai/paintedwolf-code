-- name: UpsertWorkerDecision :exec
INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at, id, delivered_at)
VALUES (?, ?, ?, ?, ?, NULL)
ON CONFLICT(child_session_id) DO UPDATE SET
    job_id = excluded.job_id,
    decision_json = excluded.decision_json,
    created_at = excluded.created_at,
    id = excluded.id,
    delivered_at = NULL;

-- name: GetWorkerDecision :one
SELECT child_session_id, job_id, decision_json, created_at
FROM worker_decisions
WHERE child_session_id = ?;

-- name: GetWorkerDecisionByJob :one
SELECT child_session_id, job_id, decision_json, created_at
FROM worker_decisions
WHERE job_id = ?;

-- name: DeleteWorkerDecision :exec
DELETE FROM worker_decisions
WHERE child_session_id = ?;

-- name: DeleteWorkerDecisionByJob :exec
DELETE FROM worker_decisions
WHERE job_id = ?;
