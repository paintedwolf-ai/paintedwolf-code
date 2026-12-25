-- name: InsertBlueprintMove :exec
INSERT INTO blueprint_moves(project_id, from_path, to_path, plan_id, file_entry, created_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetBlueprintMove :one
SELECT project_id, from_path, to_path, plan_id, file_entry, created_at
FROM blueprint_moves
WHERE project_id = ?;

-- name: ListBlueprintMoveProjects :many
SELECT project_id FROM blueprint_moves ORDER BY created_at, project_id;

-- name: DeleteBlueprintMove :exec
DELETE FROM blueprint_moves WHERE project_id = ?;
