-- Durable citation-only mid-turn note repair targets.

-- name: RetirePendingMidTurnNoteRepair :exec
UPDATE mid_turn_note_repairs
SET status = 'retired',
    screened_draft_text = '',
    evidence_boundary_json = '{}',
    updated_at = ?
WHERE session_id = ? AND status = 'pending';

-- name: NextMidTurnNoteRepairDraftRevision :one
SELECT CAST(COALESCE(MAX(draft_revision), 0) + 1 AS INTEGER) AS next_revision
FROM mid_turn_note_repairs
WHERE session_id = ? AND carrier_id = ?;

-- name: InsertPendingMidTurnNoteRepair :exec
INSERT INTO mid_turn_note_repairs (
    session_id, carrier_id, draft_revision, intent_id, token, surface_id,
    screened_draft_ref, screened_draft_text, evidence_boundary_json,
    status, published_note_id, published_content_sha256, accepted_body_sha256,
    created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', '', '', '', ?, ?);

-- name: GetPendingMidTurnNoteRepair :one
SELECT session_id, carrier_id, draft_revision, intent_id, token, surface_id,
       screened_draft_ref, screened_draft_text, evidence_boundary_json,
       status, published_note_id, published_content_sha256, accepted_body_sha256,
       created_at, updated_at
FROM mid_turn_note_repairs
WHERE session_id = ? AND status = 'pending';

-- name: GetMidTurnNoteRepairByToken :one
SELECT session_id, carrier_id, draft_revision, intent_id, token, surface_id,
       screened_draft_ref, screened_draft_text, evidence_boundary_json,
       status, published_note_id, published_content_sha256, accepted_body_sha256,
       created_at, updated_at
FROM mid_turn_note_repairs
WHERE session_id = ? AND token = ?;

-- name: ExhaustPendingMidTurnNoteRepairByToken :exec
UPDATE mid_turn_note_repairs
SET status = 'exhausted',
    screened_draft_text = '',
    evidence_boundary_json = '{}',
    updated_at = ?
WHERE session_id = ? AND token = ? AND status = 'pending';

-- name: ExhaustPendingMidTurnNoteRepairForSession :exec
UPDATE mid_turn_note_repairs
SET status = 'exhausted',
    screened_draft_text = '',
    evidence_boundary_json = '{}',
    updated_at = ?
WHERE session_id = ? AND status = 'pending';

-- name: PublishMidTurnNoteRepair :execrows
UPDATE mid_turn_note_repairs
SET status = 'published',
    published_note_id = ?,
    published_content_sha256 = ?,
    accepted_body_sha256 = ?,
    screened_draft_text = '',
    evidence_boundary_json = '{}',
    updated_at = ?
WHERE session_id = ? AND token = ? AND intent_id = ? AND status = 'pending';
