-- name: MarkInvocationOutcomeHeldPending :exec
INSERT INTO invocation_outcomes (
    receipt_id, session_id, project_id, assistant_message_id, tool_call_id,
    tool_name, view_name, args_digest, held_handle, held_state, outcome,
    blob_rel_path, blob_sha256, retained_bytes, facts_json, attribution_json,
    continuation_json, export_status, export_rel_path, export_sha256,
    export_bytes, export_error_code, export_meta_json, created_at, updated_at
) VALUES (
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, 'pending', 'completed',
    '', '', 0, '', ?,
    '', '', '', '',
    0, '', '', ?, ?
)
ON CONFLICT(receipt_id) DO NOTHING;

-- name: UpsertInvocationOutcome :exec
INSERT INTO invocation_outcomes (
    receipt_id, session_id, project_id, assistant_message_id, tool_call_id,
    tool_name, view_name, args_digest, held_handle, held_state, outcome,
    blob_rel_path, blob_sha256, retained_bytes, facts_json, attribution_json,
    continuation_json, export_status, export_rel_path, export_sha256,
    export_bytes, export_error_code, export_meta_json, created_at, updated_at
) VALUES (
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?, ?,
    ?, ?, ?, ?, ?,
    ?, ?, ?, ?,
    ?, ?, ?, ?, ?
)
ON CONFLICT(receipt_id) DO UPDATE SET
    view_name = CASE WHEN invocation_outcomes.view_name = '' THEN excluded.view_name ELSE invocation_outcomes.view_name END,
    held_handle = excluded.held_handle,
    held_state = excluded.held_state,
    outcome = excluded.outcome,
    blob_rel_path = excluded.blob_rel_path,
    blob_sha256 = excluded.blob_sha256,
    retained_bytes = excluded.retained_bytes,
    facts_json = excluded.facts_json,
    attribution_json = excluded.attribution_json,
    continuation_json = excluded.continuation_json,
    export_status = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_status ELSE excluded.export_status END,
    export_rel_path = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_rel_path ELSE excluded.export_rel_path END,
    export_sha256 = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_sha256 ELSE excluded.export_sha256 END,
    export_bytes = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_bytes ELSE excluded.export_bytes END,
    export_error_code = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_error_code ELSE excluded.export_error_code END,
    export_meta_json = CASE WHEN invocation_outcomes.export_status <> '' THEN invocation_outcomes.export_meta_json ELSE excluded.export_meta_json END,
    updated_at = excluded.updated_at
WHERE invocation_outcomes.held_state <> 'settled';

-- name: GetInvocationOutcomeByOccurrence :one
SELECT
    receipt.id, receipt.project_id, receipt.session_id, receipt.assistant_message_id,
    receipt.tool_call_id, receipt.tool_name, receipt.contract_digest, receipt.args_digest,
    receipt.owner, receipt.lifecycle, receipt.reversibility, receipt.evidence_policy,
    receipt.recovery_policy, receipt.status, receipt.invoked, receipt.evidence_kind,
    receipt.evidence_ref, receipt.owner_ref, receipt.source_revision,
    receipt.source_root_digest, receipt.source_verdict, receipt.isolation_code,
    receipt.isolation_disposition, receipt.failure_code,
    receipt.failure_class, receipt.failure_retryable, receipt.failure_owner_ref,
    receipt.started_at, receipt.settled_at,
    outcome.view_name, outcome.held_handle, outcome.held_state, outcome.outcome AS outcome_kind,
    outcome.blob_rel_path, outcome.blob_sha256, outcome.retained_bytes,
    outcome.facts_json, outcome.attribution_json, outcome.continuation_json,
    outcome.export_status, outcome.export_rel_path, outcome.export_sha256,
    outcome.export_bytes, outcome.export_error_code, outcome.export_meta_json
FROM invocation_outcomes outcome
JOIN invocation_receipts receipt
  ON receipt.id = outcome.receipt_id
 AND receipt.session_id = outcome.session_id
 AND receipt.project_id = outcome.project_id
 AND receipt.assistant_message_id = outcome.assistant_message_id
 AND receipt.tool_call_id = outcome.tool_call_id
 AND receipt.tool_name = outcome.tool_name
 AND receipt.args_digest = outcome.args_digest
WHERE outcome.session_id = ?
  AND outcome.project_id = ?
  AND outcome.assistant_message_id = ?
  AND outcome.tool_call_id = ?
  AND outcome.tool_name = ?
  AND outcome.view_name = ?
  AND outcome.args_digest = ?;

-- name: GetInvocationOutcomeByTuple :one
SELECT
    receipt_id, session_id, project_id, assistant_message_id, tool_call_id,
    tool_name, view_name, args_digest, held_handle, held_state, outcome,
    blob_rel_path, blob_sha256, retained_bytes, facts_json, attribution_json,
    continuation_json, export_status, export_rel_path, export_sha256,
    export_bytes, export_error_code, export_meta_json, created_at, updated_at
FROM invocation_outcomes
WHERE receipt_id = ?
  AND session_id = ?
  AND project_id = ?
  AND assistant_message_id = ?
  AND tool_call_id = ?
  AND view_name = ?
  AND args_digest = ?;

-- name: GetInvocationOutcomeByHeldHandle :one
SELECT
    outcome.receipt_id, outcome.session_id, outcome.project_id, outcome.assistant_message_id, outcome.tool_call_id,
    outcome.tool_name, outcome.view_name, outcome.args_digest, outcome.held_handle, outcome.held_state, outcome.outcome,
    outcome.blob_rel_path, outcome.blob_sha256, outcome.retained_bytes, outcome.facts_json, outcome.attribution_json,
    outcome.continuation_json, outcome.export_status, outcome.export_rel_path, outcome.export_sha256,
    outcome.export_bytes, outcome.export_error_code, outcome.export_meta_json, outcome.created_at, outcome.updated_at,
    CAST(COALESCE((
        SELECT json_extract(call.value, '$.args')
        FROM messages assistant, json_each(assistant.tool_calls_json) call
        WHERE assistant.session_id = outcome.session_id
          AND assistant.id = outcome.assistant_message_id
          AND assistant.role = 'assistant'
          AND assistant.draft_status NOT IN ('withdrawn', 'rejected')
          AND assistant.tool_calls_json <> ''
          AND json_extract(call.value, '$.id') = outcome.tool_call_id
        LIMIT 1
    ), '') AS TEXT) AS original_args_json
FROM invocation_outcomes outcome
JOIN invocation_receipts receipt
  ON receipt.id = outcome.receipt_id
 AND receipt.session_id = outcome.session_id
 AND receipt.project_id = outcome.project_id
 AND receipt.assistant_message_id = outcome.assistant_message_id
 AND receipt.tool_call_id = outcome.tool_call_id
 AND receipt.tool_name = outcome.tool_name
 AND receipt.args_digest = outcome.args_digest
WHERE outcome.session_id = ?
  AND outcome.project_id = ?
  AND outcome.held_handle = ?;

-- name: UpdateInvocationOutcomeExport :execrows
UPDATE invocation_outcomes
SET export_status = ?,
    export_rel_path = ?,
    export_sha256 = ?,
    export_bytes = ?,
    export_error_code = ?,
    export_meta_json = ?,
    updated_at = ?
WHERE receipt_id = ?
  AND session_id = ?
  AND project_id = ?
  AND assistant_message_id = ?
  AND tool_call_id = ?
  AND view_name = ?
  AND args_digest = ?;

-- name: ListSessionInvocationOutcomesOldest :many
SELECT receipt_id, project_id, blob_rel_path, retained_bytes
FROM invocation_outcomes
WHERE session_id = ?
ORDER BY created_at, receipt_id;

-- name: DeleteInvocationOutcome :exec
DELETE FROM invocation_outcomes
WHERE receipt_id = ? AND session_id = ?;

-- name: ListCompletedBoundOutcomesWithoutResult :many
SELECT
    receipt.id, receipt.project_id, receipt.session_id, receipt.assistant_message_id,
    receipt.tool_call_id, receipt.tool_name, receipt.contract_digest, receipt.args_digest,
    receipt.owner, receipt.lifecycle, receipt.reversibility, receipt.evidence_policy,
    receipt.recovery_policy, receipt.status, receipt.invoked, receipt.evidence_kind,
    receipt.evidence_ref, receipt.owner_ref, receipt.source_revision,
    receipt.source_root_digest, receipt.source_verdict, receipt.isolation_code,
    receipt.isolation_disposition, receipt.failure_code,
    receipt.failure_class, receipt.failure_retryable, receipt.failure_owner_ref,
    receipt.started_at, receipt.settled_at,
    outcome.session_id AS outcome_session_id, outcome.project_id AS outcome_project_id,
    outcome.assistant_message_id AS outcome_assistant_message_id,
    outcome.tool_call_id AS outcome_tool_call_id, outcome.tool_name AS outcome_tool_name,
    outcome.args_digest AS outcome_args_digest,
    outcome.view_name, outcome.held_handle, outcome.held_state, outcome.outcome AS outcome_kind,
    outcome.blob_rel_path, outcome.blob_sha256, outcome.retained_bytes,
    outcome.facts_json, outcome.attribution_json, outcome.continuation_json,
    outcome.export_status, outcome.export_rel_path, outcome.export_sha256,
    outcome.export_bytes, outcome.export_error_code, outcome.export_meta_json,
    CAST(COALESCE((
        SELECT json_extract(call.value, '$.args')
        FROM messages assistant, json_each(assistant.tool_calls_json) call
        WHERE assistant.session_id = receipt.session_id
          AND assistant.id = receipt.assistant_message_id
          AND assistant.role = 'assistant'
          AND assistant.draft_status NOT IN ('withdrawn', 'rejected')
          AND assistant.tool_calls_json <> ''
          AND json_extract(call.value, '$.id') = receipt.tool_call_id
        LIMIT 1
    ), '') AS TEXT) AS original_args_json
FROM invocation_receipts receipt
JOIN invocation_outcomes outcome
  ON outcome.receipt_id = receipt.id
 AND outcome.session_id = receipt.session_id
 AND outcome.project_id = receipt.project_id
 AND outcome.assistant_message_id = receipt.assistant_message_id
 AND outcome.tool_call_id = receipt.tool_call_id
 AND outcome.tool_name = receipt.tool_name
 AND outcome.args_digest = receipt.args_digest
WHERE receipt.status = 'completed'
  AND outcome.held_state = ''
  AND EXISTS (
      SELECT 1 FROM messages assistant, json_each(assistant.tool_calls_json) call
      WHERE assistant.session_id = receipt.session_id
        AND assistant.id = receipt.assistant_message_id
        AND assistant.role = 'assistant'
        AND assistant.draft_status NOT IN ('withdrawn', 'rejected')
        AND assistant.tool_calls_json <> ''
        AND json_extract(call.value, '$.id') = receipt.tool_call_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM messages
      WHERE messages.session_id = receipt.session_id
        AND messages.tool_result_call_id = receipt.tool_call_id
  )
ORDER BY receipt.settled_at, receipt.id
LIMIT 256;

-- name: ListSessionCompletedBoundOutcomesWithoutResult :many
SELECT
    receipt.id, receipt.project_id, receipt.session_id, receipt.assistant_message_id,
    receipt.tool_call_id, receipt.tool_name, receipt.contract_digest, receipt.args_digest,
    receipt.owner, receipt.lifecycle, receipt.reversibility, receipt.evidence_policy,
    receipt.recovery_policy, receipt.status, receipt.invoked, receipt.evidence_kind,
    receipt.evidence_ref, receipt.owner_ref, receipt.source_revision,
    receipt.source_root_digest, receipt.source_verdict, receipt.isolation_code,
    receipt.isolation_disposition, receipt.failure_code,
    receipt.failure_class, receipt.failure_retryable, receipt.failure_owner_ref,
    receipt.started_at, receipt.settled_at,
    outcome.session_id AS outcome_session_id, outcome.project_id AS outcome_project_id,
    outcome.assistant_message_id AS outcome_assistant_message_id,
    outcome.tool_call_id AS outcome_tool_call_id, outcome.tool_name AS outcome_tool_name,
    outcome.args_digest AS outcome_args_digest,
    outcome.view_name, outcome.held_handle, outcome.held_state, outcome.outcome AS outcome_kind,
    outcome.blob_rel_path, outcome.blob_sha256, outcome.retained_bytes,
    outcome.facts_json, outcome.attribution_json, outcome.continuation_json,
    outcome.export_status, outcome.export_rel_path, outcome.export_sha256,
    outcome.export_bytes, outcome.export_error_code, outcome.export_meta_json,
    CAST(COALESCE((
        SELECT json_extract(call.value, '$.args')
        FROM messages assistant, json_each(assistant.tool_calls_json) call
        WHERE assistant.session_id = receipt.session_id
          AND assistant.id = receipt.assistant_message_id
          AND assistant.role = 'assistant'
          AND assistant.draft_status NOT IN ('withdrawn', 'rejected')
          AND assistant.tool_calls_json <> ''
          AND json_extract(call.value, '$.id') = receipt.tool_call_id
        LIMIT 1
    ), '') AS TEXT) AS original_args_json
FROM invocation_receipts receipt
JOIN invocation_outcomes outcome
  ON outcome.receipt_id = receipt.id
 AND outcome.session_id = receipt.session_id
 AND outcome.project_id = receipt.project_id
 AND outcome.assistant_message_id = receipt.assistant_message_id
 AND outcome.tool_call_id = receipt.tool_call_id
 AND outcome.tool_name = receipt.tool_name
 AND outcome.args_digest = receipt.args_digest
WHERE receipt.session_id = ?
  AND receipt.status = 'completed'
  AND outcome.held_state = ''
  AND EXISTS (
      SELECT 1 FROM messages assistant, json_each(assistant.tool_calls_json) call
      WHERE assistant.session_id = receipt.session_id
        AND assistant.id = receipt.assistant_message_id
        AND assistant.role = 'assistant'
        AND assistant.draft_status NOT IN ('withdrawn', 'rejected')
        AND assistant.tool_calls_json <> ''
        AND json_extract(call.value, '$.id') = receipt.tool_call_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM messages
      WHERE messages.session_id = receipt.session_id
        AND messages.tool_result_call_id = receipt.tool_call_id
  )
ORDER BY receipt.settled_at, receipt.id
LIMIT 256;
