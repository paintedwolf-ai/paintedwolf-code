-- Coordinator progress header, ordered items and their checks, keyed by root session.

-- name: GetSessionProgressHeader :one
SELECT workflow_run_id, updated_at, document_version, next_item_seq, next_check_seq
FROM session_progress
WHERE session_id = ?;

-- name: ListSessionProgressItems :many
SELECT item_id, ord, state, label
FROM session_progress_items
WHERE session_id = ?
ORDER BY ord;

-- name: ListSessionProgressChecks :many
SELECT check_id, item_id, applied_seq, record_json
FROM session_progress_checks
WHERE session_id = ?
ORDER BY check_id;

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

-- name: InsertSessionProgressCheck :exec
INSERT INTO session_progress_checks (session_id, check_id, item_id, applied_seq, record_json)
VALUES (?, ?, ?, ?, ?);

-- name: UpdateSessionProgressCheck :exec
UPDATE session_progress_checks SET record_json = ?
WHERE session_id = ? AND check_id = ?;

-- name: DeleteSessionProgressChecksWithoutItem :exec
DELETE FROM session_progress_checks
WHERE session_progress_checks.session_id = ?
  AND item_id NOT IN (
    SELECT i.item_id FROM session_progress_items i
    WHERE i.session_id = session_progress_checks.session_id
  );

-- name: BumpSessionProgressOnClear :exec
UPDATE session_progress
SET updated_at = ?, document_version = document_version + 1
WHERE session_id = ?;
