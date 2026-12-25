-- name: CreateInvocationReceipt :exec
INSERT INTO invocation_receipts (
    id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
    contract_digest, args_digest, owner, lifecycle, reversibility,
    evidence_policy, recovery_policy, status, owner_started, invoked, started_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'running', 0, 0, ?);

-- name: MarkInvocationReceiptStarted :execrows
UPDATE invocation_receipts
SET owner_started = 1, invoked = NULL
WHERE id = ? AND status = 'running';

-- name: GetInvocationReceipt :one
SELECT
    id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
    contract_digest, args_digest, owner, lifecycle, reversibility,
    evidence_policy, recovery_policy, status, owner_started, invoked, evidence_kind,
	evidence_ref, owner_ref, source_revision, source_root_digest, source_verdict,
	isolation_code, isolation_disposition,
	failure_code, failure_class, failure_retryable, failure_owner_ref, started_at, settled_at
FROM invocation_receipts
WHERE id = ?;

-- name: ListSessionInvocationReceipts :many
SELECT
    id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
    contract_digest, args_digest, owner, lifecycle, reversibility,
    evidence_policy, recovery_policy, status, owner_started, invoked, evidence_kind,
	evidence_ref, owner_ref, source_revision, source_root_digest, source_verdict,
	isolation_code, isolation_disposition,
	failure_code, failure_class, failure_retryable, failure_owner_ref, started_at, settled_at
FROM invocation_receipts
WHERE session_id = ?
ORDER BY started_at, id;

-- name: ListSessionInvocationReceiptsFirstPage :many
SELECT
    id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
    contract_digest, args_digest, owner, lifecycle, reversibility,
    evidence_policy, recovery_policy, status, owner_started, invoked, evidence_kind,
	evidence_ref, owner_ref, source_revision, source_root_digest, source_verdict,
	isolation_code, isolation_disposition,
	failure_code, failure_class, failure_retryable, failure_owner_ref, started_at, settled_at
FROM invocation_receipts
WHERE session_id = sqlc.arg(session_id)
ORDER BY started_at, id
LIMIT sqlc.arg(limit_count);

-- name: ListSessionInvocationReceiptsAfterKeyset :many
SELECT
    id, project_id, session_id, assistant_message_id, tool_call_id, tool_name,
    contract_digest, args_digest, owner, lifecycle, reversibility,
    evidence_policy, recovery_policy, status, owner_started, invoked, evidence_kind,
	evidence_ref, owner_ref, source_revision, source_root_digest, source_verdict,
	isolation_code, isolation_disposition,
	failure_code, failure_class, failure_retryable, failure_owner_ref, started_at, settled_at
FROM invocation_receipts
WHERE session_id = sqlc.arg(session_id)
  AND (started_at > sqlc.arg(started_at) OR (started_at = sqlc.arg(started_at) AND id > sqlc.arg(id)))
ORDER BY started_at, id
LIMIT sqlc.arg(limit_count);

-- name: ListSettledInvocationReceiptsWithoutResult :many
SELECT
    receipt.id, receipt.project_id, receipt.session_id, receipt.assistant_message_id,
    receipt.tool_call_id, receipt.tool_name, receipt.contract_digest, receipt.args_digest,
    receipt.owner, receipt.lifecycle, receipt.reversibility, receipt.evidence_policy,
    receipt.recovery_policy, receipt.status, receipt.owner_started, receipt.invoked, receipt.evidence_kind,
    receipt.evidence_ref, receipt.owner_ref, receipt.source_revision,
    receipt.source_root_digest, receipt.source_verdict, receipt.isolation_code,
    receipt.isolation_disposition, receipt.failure_code,
    receipt.failure_class, receipt.failure_retryable, receipt.failure_owner_ref,
    receipt.started_at, receipt.settled_at
FROM invocation_receipts receipt
WHERE receipt.status IN (
    -- codegen:InvocationStatus.unsuccessful:start
    'rejected', 'error', 'interrupted'
    -- codegen:InvocationStatus.unsuccessful:end
)
  AND receipt.failure_code <> ''
  AND EXISTS (
      SELECT 1 FROM messages assistant, json_each(assistant.tool_calls_json) call
      WHERE assistant.session_id = receipt.session_id
        AND assistant.id = receipt.assistant_message_id
        AND assistant.role = 'assistant'
        AND assistant.draft_status NOT IN (
            -- codegen:DraftStatus.discarded:start
            'withdrawn', 'rejected'
            -- codegen:DraftStatus.discarded:end
        )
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

-- name: ListSessionSettledInvocationReceiptsWithoutResult :many
SELECT
    receipt.id, receipt.project_id, receipt.session_id, receipt.assistant_message_id,
    receipt.tool_call_id, receipt.tool_name, receipt.contract_digest, receipt.args_digest,
    receipt.owner, receipt.lifecycle, receipt.reversibility, receipt.evidence_policy,
    receipt.recovery_policy, receipt.status, receipt.owner_started, receipt.invoked, receipt.evidence_kind,
    receipt.evidence_ref, receipt.owner_ref, receipt.source_revision,
    receipt.source_root_digest, receipt.source_verdict, receipt.isolation_code,
    receipt.isolation_disposition, receipt.failure_code,
    receipt.failure_class, receipt.failure_retryable, receipt.failure_owner_ref,
    receipt.started_at, receipt.settled_at
FROM invocation_receipts receipt
WHERE receipt.session_id = ?
  AND receipt.status IN (
      -- codegen:InvocationStatus.unsuccessful:start
      'rejected', 'error', 'interrupted'
      -- codegen:InvocationStatus.unsuccessful:end
  )
  AND receipt.failure_code <> ''
  AND EXISTS (
      SELECT 1 FROM messages assistant, json_each(assistant.tool_calls_json) call
      WHERE assistant.session_id = receipt.session_id
        AND assistant.id = receipt.assistant_message_id
        AND assistant.role = 'assistant'
        AND assistant.draft_status NOT IN (
            -- codegen:DraftStatus.discarded:start
            'withdrawn', 'rejected'
            -- codegen:DraftStatus.discarded:end
        )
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

-- name: SettleInvocationReceipt :execrows
UPDATE invocation_receipts
SET status = sqlc.arg(status),
	owner_started = CASE WHEN owner_started = 1 OR CAST(sqlc.arg(owner_started) AS INTEGER) = 1 THEN 1 ELSE 0 END,
	invoked = sqlc.arg(invoked),
	evidence_kind = sqlc.arg(evidence_kind),
	evidence_ref = sqlc.arg(evidence_ref),
	owner_ref = sqlc.arg(owner_ref),
	failure_code = sqlc.arg(failure_code),
	failure_class = sqlc.arg(failure_class),
	failure_retryable = sqlc.arg(failure_retryable),
	failure_owner_ref = sqlc.arg(failure_owner_ref),
	isolation_code = sqlc.arg(isolation_code),
	isolation_disposition = sqlc.arg(isolation_disposition),
	source_revision = sqlc.arg(source_revision),
	source_root_digest = sqlc.arg(source_root_digest),
	source_verdict = sqlc.arg(source_verdict),
	settled_at = sqlc.arg(settled_at)
WHERE id = sqlc.arg(id) AND status = 'running';

-- name: InterruptRunningInvocationReceipts :execrows
UPDATE invocation_receipts
SET status = 'interrupted',
	evidence_kind = 'recovery',
	invoked = CASE WHEN owner_started = 1 THEN NULL ELSE 0 END,
	failure_code = 'TOOL_OWNER_INTERRUPTED',
	failure_class = 'interrupted',
	failure_retryable = CASE
		WHEN owner_started = 0 THEN 1
		WHEN recovery_policy = 'none' THEN 1
		ELSE 0
	END,
	failure_owner_ref = owner,
	settled_at = ?
WHERE status = 'running';

-- name: InterruptRunningSessionInvocationReceipts :execrows
UPDATE invocation_receipts
SET status = 'interrupted',
	evidence_kind = 'user_stop',
	invoked = CASE WHEN owner_started = 1 THEN NULL ELSE 0 END,
	failure_code = 'TOOL_OWNER_INTERRUPTED',
	failure_class = 'interrupted',
	failure_retryable = CASE
		WHEN owner_started = 0 THEN 1
		WHEN recovery_policy = 'none' THEN 1
		ELSE 0
	END,
	failure_owner_ref = owner,
	settled_at = ?
WHERE session_id = ? AND status = 'running';
