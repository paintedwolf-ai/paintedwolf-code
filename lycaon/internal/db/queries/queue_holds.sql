-- name: ListSessionQueueHolders :many
SELECT holder FROM queue_holds WHERE session_id = ? ORDER BY holder;

-- name: HoldSessionQueue :exec
INSERT INTO queue_holds (session_id, holder) VALUES (?, '')
ON CONFLICT(session_id, holder) DO NOTHING;

-- name: SetSessionQueueArranging :exec
INSERT INTO queue_holds (session_id, holder) VALUES (?, ?)
ON CONFLICT(session_id, holder) DO NOTHING;

-- name: ClearSessionQueueArranging :exec
DELETE FROM queue_holds WHERE session_id = ? AND holder = ?;

-- name: ReleaseSessionQueue :exec
DELETE FROM queue_holds WHERE session_id = ?;
