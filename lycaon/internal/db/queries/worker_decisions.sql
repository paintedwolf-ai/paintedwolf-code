-- name: UpsertWorkerDecision :exec
INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at, request_tool_call_id)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(child_session_id) DO UPDATE SET
    job_id = excluded.job_id,
    decision_json = excluded.decision_json,
    created_at = excluded.created_at,
    request_tool_call_id = excluded.request_tool_call_id;

-- name: GetWorkerDecision :one
SELECT child_session_id, job_id, decision_json, created_at, request_tool_call_id
FROM worker_decisions
WHERE child_session_id = ?;

-- name: GetWorkerDecisionByJob :one
SELECT child_session_id, job_id, decision_json, created_at, request_tool_call_id
FROM worker_decisions
WHERE job_id = ?;

-- name: DeleteWorkerDecision :exec
DELETE FROM worker_decisions
WHERE child_session_id = ?;

-- name: DeleteWorkerDecisionByJob :exec
DELETE FROM worker_decisions
WHERE job_id = ?;
