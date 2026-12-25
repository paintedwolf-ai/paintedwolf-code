-- name: GetWorkerParentGeneration :one
SELECT CAST(COALESCE(
    (SELECT worker_generation FROM sessions WHERE id = ?),
    0
) AS INTEGER) AS generation;
