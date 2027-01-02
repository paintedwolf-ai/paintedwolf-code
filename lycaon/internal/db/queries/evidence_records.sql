-- Per-session evidence ledger (grounding handles).

-- name: ListEvidenceRecords :many
SELECT project_id, handle, kind, shape, fidelity, source_tool, path, root_id, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
FROM evidence_records
WHERE session_id = ?
ORDER BY ordinal ASC;

-- MaxCustodySeq returns the highest custody_seq recorded in a session's
-- evidence ledger via a single covering-index seek.
-- name: MaxCustodySeq :one
SELECT CAST(COALESCE(MAX(CAST(json_extract(line_ranges, '$.custody_seq') AS INTEGER)), 0) AS INTEGER) AS max_custody_seq
FROM evidence_records
WHERE session_id = ? AND json_extract(line_ranges, '$.custody_seq') IS NOT NULL;

-- name: HasUntrustedEvidence :one
SELECT EXISTS (
    SELECT 1 FROM evidence_records
    WHERE session_id = ? AND marks_untrusted = 1
) AS present;

-- InsertEvidenceRecordIfAbsent reports rows-affected so callers can tell a fresh
-- insert (which bumps the untrusted counter) from a no-op re-upsert.
-- name: InsertEvidenceRecordIfAbsent :execrows
INSERT INTO evidence_records (
    session_id, project_id, handle, ordinal, kind, shape, fidelity, source_tool, marks_untrusted,
    path, root_id, url, line_ranges, content_blob_sha256, truncated, survey, superseded_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)
ON CONFLICT(session_id, handle) DO NOTHING;

-- name: MarkEvidenceRecordSuperseded :exec
UPDATE evidence_records
SET superseded_by = ?
WHERE session_id = ? AND handle = ? AND superseded_by IS NULL AND handle != ?;

-- ReplaceEvidenceRecordText stores the screened copy of what a record says.
-- name: ReplaceEvidenceRecordText :execrows
UPDATE evidence_records
SET path = ?, url = ?, line_ranges = ?, content_blob_sha256 = ?
WHERE session_id = ? AND handle = ?;

-- NextEvidenceOrdinalForKind returns 1 for the first record of a kind; ordinals
-- start at 1, so COALESCE over the empty case is exact.
-- name: NextEvidenceOrdinalForKind :one
SELECT COALESCE(MAX(ordinal), 0) + 1 AS next_ordinal
FROM evidence_records
WHERE session_id = ? AND kind = ?;

-- FindSourceDeliveryHandle returns the record already holding this exact
-- delivered source window, so a confirmed delivery commits once.
-- name: FindSourceDeliveryHandle :one
SELECT handle
FROM evidence_records
WHERE session_id = sqlc.arg(session_id)
  AND json_extract(line_ranges, '$.source_delivery.response_id') = sqlc.arg(response_id)
  AND json_extract(line_ranges, '$.source_delivery.delivery_id') = sqlc.arg(delivery_id)
  AND json_extract(line_ranges, '$.source_delivery.source.SHA256') = sqlc.arg(source_sha256)
  AND json_extract(line_ranges, '$.source_delivery.source.SourceID') = sqlc.arg(source_id)
  AND json_extract(line_ranges, '$.source_delivery.source.Revision') = sqlc.arg(source_revision)
  AND json_extract(line_ranges, '$.source_delivery.source_start_byte') = CAST(sqlc.arg(source_start_byte) AS INTEGER)
  AND json_extract(line_ranges, '$.source_delivery.source_end_byte') = CAST(sqlc.arg(source_end_byte) AS INTEGER);

-- ListSourceDeliveries returns one source window for each content of one file
-- that the session read, newest first, whether or not a later record replaced it.
-- name: ListSourceDeliveries :many
SELECT line_ranges
FROM evidence_records
WHERE session_id = ? AND path = ? AND root_id = ?
  AND json_valid(line_ranges)
  AND json_type(line_ranges, '$.source_delivery') = 'object'
GROUP BY CASE WHEN json_valid(line_ranges) THEN json_extract(line_ranges, '$.source_delivery.source.SourceID') END,
  CASE WHEN json_valid(line_ranges) THEN json_extract(line_ranges, '$.source_delivery.source.SHA256') END
ORDER BY MAX(ordinal) DESC;

-- ListSourceDeliveryPathsUnder names the files in one folder of which the
-- session read a source window. An empty folder is the whole root.
-- name: ListSourceDeliveryPathsUnder :many
SELECT DISTINCT path
FROM evidence_records
WHERE session_id = sqlc.arg(session_id) AND root_id = sqlc.arg(root_id)
  AND (sqlc.arg(folder) = '' OR substr(path, 1, length(sqlc.arg(folder)) + 1) = sqlc.arg(folder) || '/')
  AND json_valid(line_ranges)
  AND json_type(line_ranges, '$.source_delivery') = 'object'
ORDER BY path;

-- ListRecentSourceDeliveryPaths returns up to page_limit distinct (root_id, path)
-- pairs of source deliveries for one session, most recently read first, with the
-- total distinct count on each row so callers know how many earlier reads were
-- left out. Uses the same delivery condition as ListSourceDeliveryPathsUnder.
-- name: ListRecentSourceDeliveryPaths :many
WITH distinct_reads AS (
    SELECT root_id, path, MAX(ordinal) AS latest_ordinal
    FROM evidence_records
    WHERE session_id = sqlc.arg(session_id)
      AND trim(path) != ''
      AND json_valid(line_ranges)
      AND json_type(line_ranges, '$.source_delivery') = 'object'
    GROUP BY root_id, path
)
SELECT root_id, path, CAST(COUNT(*) OVER () AS INTEGER) AS total_count
FROM distinct_reads
ORDER BY latest_ordinal DESC, path ASC, root_id ASC
LIMIT sqlc.arg(page_limit);
