-- RecordSourceChatFile adds a chat's relations to an outside file.
-- name: RecordSourceChatFile :exec
INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
VALUES (sqlc.arg(session_id), sqlc.arg(file_id), sqlc.arg(changed), sqlc.arg(read), sqlc.arg(opened), sqlc.arg(ts), sqlc.arg(ts))
ON CONFLICT(session_id, file_id) DO UPDATE SET
    changed = max(source_chat_files.changed, excluded.changed),
    read = max(source_chat_files.read, excluded.read),
    opened = max(source_chat_files.opened, excluded.opened),
    last_ts = excluded.last_ts;

-- name: ListSourceChatFiles :many
SELECT c.session_id, c.file_id, c.changed, c.read, c.opened, c.first_ts, c.last_ts
FROM source_chat_files c
JOIN sessions s ON s.id = c.session_id
WHERE c.session_id = sqlc.arg(session_id)
ORDER BY c.first_ts, c.file_id;

-- name: SourceFileReferencedInProject :one
SELECT EXISTS (
    SELECT 1 FROM source_chat_files c
    JOIN sessions s ON s.id = c.session_id
    WHERE c.file_id = sqlc.arg(file_id) AND s.project_id = sqlc.arg(project_id)
) OR EXISTS (
    SELECT 1 FROM editor_documents d
    WHERE d.file_id = sqlc.arg(file_id) AND d.project_id = sqlc.arg(project_id)
) AS referenced;

-- name: AdoptSourceDirectoryAsRoot :exec
UPDATE source_directories SET parent_id = NULL, name = '', root_id = sqlc.arg(root_id)
WHERE id = sqlc.arg(directory_id) AND present = 1;

-- name: MoveSourceDirectoryRoot :exec
UPDATE source_directories SET root_id = sqlc.arg(root_id) WHERE id = sqlc.arg(directory_id);

-- name: MoveSourceDirectoryHeadsRoot :exec
UPDATE source_head_entries SET root_id = sqlc.arg(root_id) WHERE directory_id = sqlc.arg(directory_id);

-- name: MoveOutsideEditorDocuments :exec
UPDATE editor_documents
SET root_id = sqlc.arg(root_id), path = substr(path, length(sqlc.arg(prefix)) + 2)
WHERE project_id = sqlc.arg(project_id) AND root_id = sqlc.arg(outside_root_id)
  AND substr(path, 1, length(sqlc.arg(prefix)) + 1) = sqlc.arg(prefix) || '/';
