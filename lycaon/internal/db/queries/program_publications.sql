-- name: BeginProgramPublication :execrows
INSERT INTO invocation_program_publications (program_id, session_id)
SELECT p.id, r.session_id
FROM invocation_programs p JOIN invocation_receipts r ON r.id = p.parent_receipt_id
WHERE p.id = sqlc.arg(program_id) AND r.session_id = sqlc.arg(session_id)
ON CONFLICT (program_id) DO NOTHING;

-- name: GetProgramPublication :one
SELECT state, intent_json, intent_digest, primary_custody_start, shared_custody_start
FROM invocation_program_publications
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id);

-- name: StageProgramPublication :execrows
UPDATE invocation_program_publications
SET state = 'staged', intent_json = sqlc.arg(intent_json), intent_digest = sqlc.arg(intent_digest),
    primary_custody_start = sqlc.arg(primary_custody_start),
    chat_session_id = sqlc.arg(chat_session_id), shared_custody_start = sqlc.arg(shared_custody_start)
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id) AND state = 'preparing';

-- name: CommitProgramPublication :execrows
UPDATE invocation_program_publications
SET state = 'committed', intent_json = '',
    primary_custody_start = 0, chat_session_id = '', shared_custody_start = 0
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id) AND state = 'staged'
    AND intent_digest = sqlc.arg(intent_digest);

-- name: CommitPreparingProgramPublication :execrows
UPDATE invocation_program_publications
SET state = 'committed', intent_json = '', intent_digest = sqlc.arg(intent_digest),
    primary_custody_start = 0, chat_session_id = '', shared_custody_start = 0,
    materialized = 1
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id) AND state = 'preparing';

-- name: MarkProgramPublicationMaterialized :execrows
UPDATE invocation_program_publications
SET materialized = 1
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id) AND state = 'committed';

-- name: AbandonProgramPublication :execrows
UPDATE invocation_program_publications
SET state = 'abandoned'
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id) AND state = 'preparing';

-- name: ListRecoverableProgramPublications :many
SELECT p.session_id, p.program_id, p.state
FROM invocation_program_publications p
JOIN invocation_programs pr ON pr.id = p.program_id
WHERE (
    p.state IN (
        -- codegen:ProgramPublicationState.written:start
        'staged', 'committed'
        -- codegen:ProgramPublicationState.written:end
    )
    OR (p.state = 'preparing' AND (
        pr.state != 'running'
        OR EXISTS (
            SELECT 1 FROM invocation_program_publication_fallbacks f WHERE f.program_id = p.program_id
        )
    ))
) AND p.materialized = 0 AND p.program_id > sqlc.arg(after_program_id)
ORDER BY p.program_id LIMIT sqlc.arg(page_size);

-- name: MaxPrimaryStagedProgramCustodyStart :one
SELECT CAST(COALESCE(MAX(primary_custody_start), 0) AS INTEGER)
FROM invocation_program_publications
WHERE state = 'staged' AND session_id = ? AND primary_custody_start > 0;

-- name: MaxSharedStagedProgramCustodyStart :one
SELECT CAST(COALESCE(MAX(shared_custody_start), 0) AS INTEGER)
FROM invocation_program_publications
WHERE state = 'staged' AND chat_session_id = ? AND shared_custody_start > 0;

-- name: InsertProgramPublicationPage :exec
INSERT INTO invocation_program_publication_pages (program_id, page_index, page_json)
VALUES (sqlc.arg(program_id), sqlc.arg(page_index), sqlc.arg(page_json));

-- name: ListProgramPublicationPages :many
SELECT page_index, page_json
FROM invocation_program_publication_pages
WHERE program_id = sqlc.arg(program_id)
ORDER BY page_index;

-- name: DeleteProgramPublicationPages :exec
DELETE FROM invocation_program_publication_pages
WHERE program_id = sqlc.arg(program_id);

-- name: AppendProgramPublicationFallback :exec
INSERT INTO invocation_program_publication_fallbacks (program_id, portion_index, session_id, fallback_json, fallback_digest)
VALUES (
    sqlc.arg(program_id),
    COALESCE((SELECT MAX(portion_index) + 1 FROM invocation_program_publication_fallbacks WHERE program_id = sqlc.arg(program_id)), 0),
    sqlc.arg(session_id),
    sqlc.arg(fallback_json),
    sqlc.arg(fallback_digest)
);

-- name: ListProgramPublicationFallbacks :many
SELECT portion_index, fallback_json, fallback_digest
FROM invocation_program_publication_fallbacks
WHERE program_id = sqlc.arg(program_id) AND session_id = sqlc.arg(session_id)
ORDER BY portion_index;

-- name: DeleteProgramPublicationFallback :exec
DELETE FROM invocation_program_publication_fallbacks
WHERE program_id = sqlc.arg(program_id);
