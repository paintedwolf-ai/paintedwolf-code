-- Coordinator progress header, ordered items, keyed by root session.

-- name: GetSessionProgressHeader :one
SELECT workflow_run_id, updated_at, document_version, next_item_seq, next_check_seq
FROM session_progress
WHERE session_id = ?;

-- name: ListSessionProgressItems :many
SELECT item_id, ord, state, label
FROM session_progress_items
WHERE session_id = ?
ORDER BY ord;

-- name: UpsertSessionProgressHeader :exec
INSERT INTO session_progress (session_id, workflow_run_id, updated_at, document_version, next_item_seq, next_check_seq)
VALUES (?, ?, ?, 1, ?, ?)
ON CONFLICT(session_id) DO UPDATE SET
    workflow_run_id = excluded.workflow_run_id,
    updated_at = excluded.updated_at,
    document_version = session_progress.document_version + 1,
    next_item_seq = excluded.next_item_seq,
    next_check_seq = excluded.next_check_seq;

-- name: MintSessionProgressItem :one
INSERT INTO session_progress (session_id, updated_at, next_item_seq)
VALUES (?, ?, 2)
ON CONFLICT(session_id) DO UPDATE SET next_item_seq = session_progress.next_item_seq + 1
RETURNING next_item_seq - 1;

-- name: MintSessionProgressCheck :one
INSERT INTO session_progress (session_id, updated_at, next_check_seq)
VALUES (?, ?, 2)
ON CONFLICT(session_id) DO UPDATE SET next_check_seq = session_progress.next_check_seq + 1
RETURNING next_check_seq - 1;

-- name: DeleteSessionProgressItems :exec
DELETE FROM session_progress_items
WHERE session_id = ?;

-- name: InsertSessionProgressItem :exec
INSERT INTO session_progress_items (session_id, item_id, ord, state, label)
VALUES (?, ?, ?, ?, ?);

-- name: BumpSessionProgressOnClear :exec
UPDATE session_progress
SET updated_at = ?, document_version = document_version + 1
WHERE session_id = ?;
