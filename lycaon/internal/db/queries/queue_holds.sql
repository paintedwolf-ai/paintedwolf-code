-- name: SessionQueueHold :one
SELECT paused, arranging FROM queue_holds WHERE session_id = ?;

-- name: HoldSessionQueue :exec
INSERT INTO queue_holds (session_id, paused, arranging) VALUES (?, 1, 0)
ON CONFLICT(session_id) DO UPDATE SET paused = 1;

-- name: SetSessionQueueArranging :exec
INSERT INTO queue_holds (session_id, paused, arranging) VALUES (?, 0, 1)
ON CONFLICT(session_id) DO UPDATE SET arranging = 1;

-- name: DeleteUnpausedSessionQueueHold :exec
DELETE FROM queue_holds WHERE session_id = ? AND paused = 0;

-- name: ClearPausedSessionQueueArranging :exec
UPDATE queue_holds SET arranging = 0 WHERE session_id = ? AND paused = 1;

-- name: ReleaseSessionQueue :exec
DELETE FROM queue_holds WHERE session_id = ?;
