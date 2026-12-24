-- name: ListChatScreenings :many
SELECT s.id, s.project_id, CAST(COALESCE(t.screened, '') AS TEXT) AS screened
FROM sessions s LEFT JOIN stored_text_screenings t ON t.session_id = s.id
WHERE s.root_session_id = sqlc.arg(root_session_id)
ORDER BY s.id;

-- name: OweStoredTextScreening :exec
INSERT INTO stored_text_screenings (session_id, screened, rewriting)
SELECT id, '', 0 FROM sessions WHERE id = sqlc.arg(session_id)
ON CONFLICT(session_id) DO UPDATE SET screened = '';

-- name: StartStoredTextScreening :one
UPDATE stored_text_screenings SET rewriting = 1 WHERE stored_text_screenings.session_id = sqlc.arg(session_id)
RETURNING CAST(EXISTS (
    SELECT 1 FROM sessions swept
    JOIN sessions member ON member.root_session_id = swept.root_session_id
    JOIN turns ON turns.session_id = member.id
    WHERE swept.id = stored_text_screenings.session_id
      AND turns.status IN (
        -- codegen:TurnStatus.unpublished:start
        'running', 'recovering'
        -- codegen:TurnStatus.unpublished:end
      )
) AS INTEGER) AS writing;

-- name: EndStoredTextScreening :exec
UPDATE stored_text_screenings SET screened = sqlc.arg(screened), rewriting = 0
WHERE session_id = sqlc.arg(session_id);

-- name: ListScreenedProjects :many
SELECT DISTINCT project_id FROM sessions ORDER BY project_id;

-- name: ListUnscreenedChats :many
SELECT DISTINCT s.root_session_id
FROM sessions s LEFT JOIN stored_text_screenings t ON t.session_id = s.id
WHERE s.project_id = sqlc.arg(project_id) AND (t.session_id IS NULL OR t.screened <> sqlc.arg(screened))
ORDER BY s.root_session_id;

-- name: GetSettledOwedChat :one
SELECT s.root_session_id
FROM sessions s
WHERE s.id = ?
  AND EXISTS (
    SELECT 1 FROM stored_text_screenings t JOIN sessions member ON member.id = t.session_id
    WHERE t.screened = '' AND member.root_session_id = s.root_session_id
  )
  AND NOT EXISTS (
    SELECT 1 FROM turns JOIN sessions member ON member.id = turns.session_id
    WHERE member.root_session_id = s.root_session_id AND turns.status IN (
      -- codegen:TurnStatus.unpublished:start
      'running', 'recovering'
      -- codegen:TurnStatus.unpublished:end
    )
  );

-- name: ListSweepFindings :many
SELECT session_id, found FROM stored_text_screenings WHERE found IS NOT NULL ORDER BY session_id;

-- name: GetSweepFindings :one
SELECT found FROM stored_text_screenings WHERE session_id = sqlc.arg(root_session_id) AND found IS NOT NULL;

-- name: PutSweepFindings :exec
INSERT INTO stored_text_screenings (session_id, screened, rewriting, found)
SELECT id, '', 0, sqlc.arg(found) FROM sessions WHERE id = sqlc.arg(root_session_id)
ON CONFLICT(session_id) DO UPDATE SET found = excluded.found;

-- name: DropSweepFindings :execrows
UPDATE stored_text_screenings SET found = NULL
WHERE session_id = sqlc.arg(root_session_id) AND found IS NOT NULL;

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
