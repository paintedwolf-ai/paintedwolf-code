-- name: InsertRecordCommit :exec
INSERT INTO record_commits (
    session_id, operation_id, position, tool_call_id, principal, state,
    commit_requests, end_requests, commit_outcome, end_outcome,
    root_id, root_generation, holder, fence, created_at, settled_at, approval_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?);

-- name: GetRecordCommit :one
SELECT session_id, operation_id, position, tool_call_id, principal, state, set_aside,
    commit_requests, end_requests, commit_outcome, end_outcome,
    root_id, root_generation, holder, fence, created_at, settled_at, stopped_at, approval_id
FROM record_commits
WHERE session_id = ? AND operation_id = ? AND position = ?;

-- name: ListUnsettledRecordCommits :many
SELECT session_id, operation_id, position, tool_call_id, principal, state, set_aside,
    commit_requests, end_requests, commit_outcome, end_outcome,
    root_id, root_generation, holder, fence, created_at, settled_at, stopped_at, approval_id
FROM record_commits
WHERE session_id = ? AND state != 'settled'
ORDER BY created_at, operation_id, position;

-- name: ListSessionsWithUnsettledRecordCommits :many
SELECT DISTINCT session_id FROM record_commits
WHERE state != 'settled'
ORDER BY session_id;

-- name: ListRecordCommitsForCall :many
SELECT session_id, operation_id, position, tool_call_id, principal, state, set_aside,
    commit_requests, end_requests, commit_outcome, end_outcome,
    root_id, root_generation, holder, fence, created_at, settled_at, stopped_at, approval_id
FROM record_commits
WHERE session_id = ? AND tool_call_id = ?
ORDER BY created_at, operation_id, position;

-- name: ClaimRecordCommit :execrows
UPDATE record_commits
SET holder = sqlc.arg(holder), fence = fence + 1
WHERE session_id = sqlc.arg(session_id) AND operation_id = sqlc.arg(operation_id) AND position = sqlc.arg(position)
  AND state = sqlc.arg(state) AND fence = sqlc.arg(fence);

-- name: DecideRecordCommit :execrows
UPDATE record_commits
SET state = sqlc.arg(next_state), set_aside = '',
    commit_outcome = sqlc.arg(commit_outcome), end_outcome = sqlc.arg(end_outcome),
    settled_at = sqlc.arg(settled_at)
WHERE session_id = sqlc.arg(session_id) AND operation_id = sqlc.arg(operation_id) AND position = sqlc.arg(position)
  AND state = sqlc.arg(state) AND fence = sqlc.arg(fence);

-- name: SetAsideRecordCommit :execrows
UPDATE record_commits
SET set_aside = sqlc.arg(set_aside)
WHERE session_id = sqlc.arg(session_id) AND operation_id = sqlc.arg(operation_id) AND position = sqlc.arg(position)
  AND state = sqlc.arg(state) AND fence = sqlc.arg(fence);

-- name: DeletePreparedRecordCommit :execrows
DELETE FROM record_commits
WHERE session_id = ? AND operation_id = ? AND position = ? AND state = 'prepared' AND fence = ?;

-- name: StopRecordCommits :exec
UPDATE record_commits
SET stopped_at = ?
WHERE session_id = ? AND state != 'settled' AND stopped_at = '';
