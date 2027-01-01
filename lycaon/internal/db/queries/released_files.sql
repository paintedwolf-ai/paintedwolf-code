-- name: ListReleasedFiles :many
SELECT name FROM released_files WHERE kind = ? ORDER BY name;

-- name: RecordReleasedFile :exec
INSERT OR IGNORE INTO released_files (kind, name) VALUES (?, ?);

-- name: DeleteReleasedFile :exec
DELETE FROM released_files WHERE kind = ? AND name = ?;
