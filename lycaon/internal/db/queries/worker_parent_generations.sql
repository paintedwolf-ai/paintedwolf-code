-- name: GetWorkerParentGeneration :one
SELECT CAST(COALESCE(
    (SELECT generation FROM worker_parent_generations WHERE parent_session_id = ?),
    0
) AS INTEGER) AS generation;
