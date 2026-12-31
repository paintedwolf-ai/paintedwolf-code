-- name: ListWorkspaceNotificationSessionIDs :many
SELECT s.id FROM project_roots r
JOIN sessions s ON s.workspace_root_id = r.id AND s.project_id = r.project_id
WHERE r.path = sqlc.arg(root_path) AND s.archived_at IS NULL AND s.id > sqlc.arg(after_id)
ORDER BY s.id LIMIT sqlc.arg(page_limit);

-- name: ListExistingSessionIDs :many
WITH requested AS (SELECT CAST(sqlc.arg(ids_json) AS TEXT) AS ids_json)
SELECT sessions.id FROM sessions CROSS JOIN requested
WHERE sessions.id IN (SELECT value FROM json_each(requested.ids_json));

-- name: ListSessionWorkAreas :many
SELECT s.id, s.scratch_name, s.root_session_id, CAST(COALESCE(a.mode, '') AS TEXT) AS effective_mode
FROM sessions s
JOIN session_mode_authority a ON a.session_id = s.id
ORDER BY s.id;

-- name: ListChatWorkAreas :many
SELECT s.id, s.scratch_name, s.root_session_id, CAST(COALESCE(a.mode, '') AS TEXT) AS effective_mode
FROM sessions s
JOIN session_mode_authority a ON a.session_id = s.id
WHERE s.root_session_id = sqlc.arg(root_id)
ORDER BY s.id;
