-- name: UpsertWorkerDecision :exec
INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(child_session_id) DO UPDATE SET
    job_id = excluded.job_id,
    decision_json = excluded.decision_json,
    created_at = CASE
        WHEN worker_decisions.job_id = excluded.job_id AND worker_decisions.decision_json = excluded.decision_json
        THEN worker_decisions.created_at
        ELSE excluded.created_at
    END;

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
