-- name: SessionQueueHeld :one
SELECT EXISTS (SELECT 1 FROM queue_holds WHERE session_id = ?);

-- name: HoldSessionQueue :exec
INSERT INTO queue_holds (session_id) VALUES (?)
ON CONFLICT(session_id) DO NOTHING;

-- name: ReleaseSessionQueue :exec
DELETE FROM queue_holds WHERE session_id = ?;
