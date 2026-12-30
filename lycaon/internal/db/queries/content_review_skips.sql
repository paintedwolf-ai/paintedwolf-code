-- name: ClearContentReviewSkip :exec
DELETE FROM content_review_skips
WHERE project_id = @project_id
  AND ((COALESCE(root_id, '') = CAST(@root_id AS TEXT) AND path = @path) OR ends_at <= CAST(@now AS TEXT));

-- name: InsertContentReviewSkip :exec
INSERT INTO content_review_skips (id, project_id, root_id, path, ends_at)
VALUES (?, ?, ?, ?, ?);

-- name: ListContentReviewSkips :many
SELECT id, COALESCE(root_id, '') AS root_id, path, ends_at
FROM content_review_skips
WHERE project_id = @project_id AND (ends_at IS NULL OR ends_at > CAST(@now AS TEXT))
ORDER BY path, root_id;

-- name: DeleteContentReviewSkip :exec
DELETE FROM content_review_skips WHERE project_id = ? AND id = ?;
