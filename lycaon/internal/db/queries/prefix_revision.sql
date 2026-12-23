-- name: GetFirstMessageOrd :one
SELECT ord FROM messages WHERE session_id = ? ORDER BY ord ASC LIMIT 1;

-- name: GetLastMessageOrd :one
SELECT ord FROM messages WHERE session_id = ? ORDER BY ord DESC LIMIT 1;

-- name: GetMessageRevisionAtOrd :one
SELECT id, seq, content, COALESCE(tool_calls_json, '') AS tool_calls_json
FROM messages WHERE session_id = ? AND ord = ? LIMIT 1;

-- name: GetLatestMessageSeq :one
SELECT seq FROM messages WHERE session_id = ? AND seq > 0 ORDER BY seq DESC LIMIT 1;

-- Explicit "seq > 0" matches partial index idx_messages_session_seq so SQLite
-- seeks in seq order without a TEMP B-TREE sort. The caller compares ord itself:
-- filtering here would let the scan pass thousands of later appends before LIMIT.
-- name: ListMessageOrdsChangedSince :many
SELECT ord FROM messages
WHERE session_id = sqlc.arg(session_id) AND seq > 0 AND seq > sqlc.arg(since_seq)
ORDER BY seq ASC LIMIT sqlc.arg(max_rows);
