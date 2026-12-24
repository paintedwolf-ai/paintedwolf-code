-- name: GetStoredTextScreening :one
SELECT s.project_id, CAST(COALESCE(t.screened, '') AS TEXT) AS screened, CAST(COALESCE(t.owed, 0) AS INTEGER) AS owed,
    CAST(EXISTS (
        SELECT 1 FROM turns JOIN sessions member ON member.id = turns.session_id
        WHERE member.root_session_id = s.root_session_id AND turns.status IN ('running', 'recovering')
    ) AS INTEGER) AS writing
FROM sessions s LEFT JOIN stored_text_screenings t ON t.session_id = s.id
WHERE s.id = ?;

-- name: PutStoredTextScreening :exec
INSERT INTO stored_text_screenings (session_id, screened, owed)
SELECT id, sqlc.arg(screened), sqlc.arg(owed) FROM sessions WHERE id = sqlc.arg(session_id)
ON CONFLICT(session_id) DO UPDATE SET screened = excluded.screened, owed = excluded.owed;

-- name: ListOwedStoredTextScreenings :many
SELECT DISTINCT s.root_session_id
FROM stored_text_screenings t JOIN sessions s ON s.id = t.session_id
WHERE t.owed = 1;

-- name: GetSettledOwedStoredTextScreening :one
SELECT s.root_session_id
FROM sessions s
WHERE s.id = ?
  AND EXISTS (
    SELECT 1 FROM stored_text_screenings t JOIN sessions member ON member.id = t.session_id
    WHERE t.owed = 1 AND member.root_session_id = s.root_session_id
  )
  AND NOT EXISTS (
    SELECT 1 FROM turns JOIN sessions member ON member.id = turns.session_id
    WHERE member.root_session_id = s.root_session_id AND turns.status IN ('running', 'recovering')
  );

-- name: ReplaceModelOutputBody :execrows
UPDATE model_outputs SET content_blob_sha256 = sqlc.arg(screened_sha256)
WHERE id = sqlc.arg(id) AND content_blob_sha256 = sqlc.arg(stored_sha256);

-- name: ReplaceCompactionViewText :execrows
UPDATE compaction_views SET view_json = sqlc.arg(screened)
WHERE session_id = sqlc.arg(session_id) AND view_json = sqlc.arg(stored);

-- name: ReplacePendingCompactionViewText :execrows
UPDATE pending_compaction_enrichments SET view_json = sqlc.arg(screened)
WHERE session_id = sqlc.arg(session_id) AND view_json = sqlc.arg(stored);

-- name: ListSessionOutputFiles :many
SELECT r.project_id, r.rel_path FROM message_spill_refs r JOIN messages m ON m.id = r.message_id WHERE m.session_id = sqlc.arg(session_id)
UNION
SELECT c.project_id, c.rel_path FROM compaction_spill_refs c WHERE c.session_id = sqlc.arg(session_id)
UNION
SELECT p.project_id, p.rel_path FROM pending_compaction_spill_refs p WHERE p.session_id = sqlc.arg(session_id)
ORDER BY 1, 2;
