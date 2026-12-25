-- name: SessionQueueHeld :one
SELECT EXISTS (SELECT 1 FROM queue_holds WHERE session_id = ?);

-- A queue that is held already keeps who held it.
-- name: HoldSessionQueue :exec
INSERT INTO queue_holds (session_id, held_by) VALUES (?, ?)
ON CONFLICT(session_id) DO NOTHING;

-- name: ReleaseSessionQueue :exec
DELETE FROM queue_holds WHERE session_id = ?;
