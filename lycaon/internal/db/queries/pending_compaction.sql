-- name: GetPendingCompactionEnrichment :one
SELECT session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at
FROM pending_compaction_enrichments
WHERE session_id = ?;

-- name: UpsertPendingCompactionEnrichment :exec
INSERT INTO pending_compaction_enrichments (
    session_id, source_generation, episode_id, chunk_revision,
    covered_through_ord, covered_through_message_id, source_seq,
    view_json, tokens_before, tokens_after, created_at
)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id) DO UPDATE SET
    source_generation = excluded.source_generation,
    episode_id = excluded.episode_id,
    chunk_revision = excluded.chunk_revision,
    covered_through_ord = excluded.covered_through_ord,
    covered_through_message_id = excluded.covered_through_message_id,
    source_seq = excluded.source_seq,
    view_json = excluded.view_json,
    tokens_before = excluded.tokens_before,
    tokens_after = excluded.tokens_after,
    created_at = excluded.created_at;

-- name: DeletePendingCompactionEnrichment :exec
DELETE FROM pending_compaction_enrichments WHERE session_id = ?;

-- name: DeletePendingCompactionEnrichmentCAS :execrows
DELETE FROM pending_compaction_enrichments
WHERE session_id = sqlc.arg(session_id)
  AND source_generation = sqlc.arg(source_generation)
  AND episode_id = sqlc.arg(episode_id)
  AND chunk_revision = sqlc.arg(chunk_revision)
  AND covered_through_ord = sqlc.arg(covered_through_ord)
  AND (
    (covered_through_message_id IS NULL AND sqlc.arg(covered_through_message_id) IS NULL) OR
    covered_through_message_id = sqlc.arg(covered_through_message_id)
  )
  AND source_seq = sqlc.arg(source_seq);

-- name: InsertPendingCompactionSpillRef :exec
INSERT INTO pending_compaction_spill_refs (session_id, project_id, rel_path)
VALUES (?, ?, ?)
ON CONFLICT(session_id, rel_path) DO NOTHING;

-- name: DeletePendingCompactionSpillRefs :exec
DELETE FROM pending_compaction_spill_refs WHERE session_id = ?;

-- name: ListSessionPendingCompactionSpillRefs :many
SELECT project_id, rel_path
FROM pending_compaction_spill_refs
WHERE session_id = ?
ORDER BY rel_path;
