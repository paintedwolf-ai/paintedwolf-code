-- name: InsertResultDecision :exec
INSERT INTO result_decisions (id, session_id, relation, result_id, request_json, tool_call_id, outcome, requested_at)
VALUES (?, ?, ?, ?, ?, ?, 'requested', ?);

-- name: GetResultDecision :one
SELECT * FROM result_decisions WHERE id = ?;

-- name: ListResultDecisions :many
SELECT * FROM result_decisions
WHERE session_id = sqlc.arg(session_id) AND relation = sqlc.arg(relation)
ORDER BY requested_at, rowid;

-- name: SettleResultDecision :execrows
UPDATE result_decisions
SET outcome = sqlc.arg(outcome), code = sqlc.arg(code), conflicting_paths_json = sqlc.arg(conflicting_paths_json),
    report_json = sqlc.arg(report_json), settled_at = sqlc.arg(settled_at)
WHERE id = sqlc.arg(id) AND outcome = 'requested';

-- A row that no run is settling any more. The act either took place, which the
-- result itself says, or it did not.
-- name: SettleLeftResultDecisions :exec
UPDATE result_decisions
SET outcome = COALESCE((
        SELECT d.change_state FROM worker_result_dispositions d
        WHERE d.result_id = result_decisions.result_id
          AND d.change_state = CASE result_decisions.relation WHEN 'landings' THEN 'landed' WHEN 'rejections' THEN 'rejected' ELSE 'shelved' END
    ), 'interrupted'),
    settled_at = sqlc.arg(settled_at)
WHERE outcome = 'requested' AND (sqlc.narg(id) IS NULL OR id = sqlc.narg(id));
