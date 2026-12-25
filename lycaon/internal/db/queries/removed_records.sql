-- name: ListRemovedRecords :many
WITH requested AS (SELECT CAST(sqlc.arg(ids_json) AS TEXT) AS ids_json)
SELECT removed_records.id FROM removed_records CROSS JOIN requested
WHERE removed_records.kind = sqlc.arg(kind)
  AND removed_records.id IN (SELECT value FROM json_each(requested.ids_json));
