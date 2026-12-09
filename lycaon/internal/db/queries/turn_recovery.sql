-- Session-scoped variants of the boot-time turn fencing in turns.sql, for
-- repairing one session while other sessions' turns keep running.

-- name: CompleteFinalizingTurnsForSession :exec
UPDATE turns
SET status = 'complete', revision = revision + 1,
    final_output_id = NULLIF(json_extract((
        SELECT checkpoint_json FROM turn_attempts
        WHERE turn_attempts.id = turns.active_attempt_id
    ), '$.final_output_id'), ''),
    result_json = json_extract((
        SELECT checkpoint_json FROM turn_attempts
        WHERE turn_attempts.id = turns.active_attempt_id
    ), '$.result'),
    error = '', updated_at = ?, completed_at = ?
WHERE turns.session_id = ? AND turns.status = 'running' AND EXISTS (
    SELECT 1 FROM turn_attempts
    WHERE turn_attempts.id = turns.active_attempt_id
      AND turn_attempts.status = 'running' AND turn_attempts.phase = 'finalizing'
);

-- name: CompleteFinalizingTurnAttemptsForSession :exec
UPDATE turn_attempts
SET status = 'complete', phase = 'complete', error = '', updated_at = ?, completed_at = ?
WHERE turn_attempts.status = 'running' AND turn_attempts.phase = 'finalizing'
  AND EXISTS (
      SELECT 1 FROM turns
      WHERE turns.active_attempt_id = turn_attempts.id AND turns.status = 'complete'
        AND turns.session_id = ?
  );

-- name: CompleteSubmissionsForRecoveredTurnsForSession :exec
UPDATE prompt_submissions
SET status = 'complete',
    result_json = (
        SELECT turns.result_json
        FROM turn_submissions
        JOIN turns ON turns.id = turn_submissions.turn_id
        WHERE turn_submissions.submission_id = prompt_submissions.id
          AND turns.status = 'complete'
    ),
    error = '', completed_at = ?
WHERE prompt_submissions.session_id = ? AND prompt_submissions.status = 'running' AND EXISTS (
    SELECT 1
    FROM turn_submissions
    JOIN turns ON turns.id = turn_submissions.turn_id
    WHERE turn_submissions.submission_id = prompt_submissions.id
      AND turns.status = 'complete'
);

-- name: InterruptRunningTurnAttemptsForSession :exec
UPDATE turn_attempts
SET status = 'interrupted', error = 'host stopped during turn execution',
    updated_at = ?, completed_at = ?
WHERE turn_attempts.status = 'running' AND EXISTS (
    SELECT 1 FROM turns WHERE turns.id = turn_attempts.turn_id AND turns.session_id = ?
);

-- name: RecoverRunningTurnsForSession :exec
UPDATE turns
SET status = CASE WHEN origin IN (
    -- codegen:TurnOrigin.resumable:start
    'user', 'worker'
    -- codegen:TurnOrigin.resumable:end
) THEN 'recovering' ELSE 'interrupted' END,
    revision = revision + 1, updated_at = ?,
    completed_at = CASE WHEN origin IN (
        -- codegen:TurnOrigin.resumable:start
        'user', 'worker'
        -- codegen:TurnOrigin.resumable:end
    ) THEN NULL ELSE ? END,
    error = 'host stopped during turn execution'
WHERE turns.session_id = ? AND turns.status = 'running';

-- name: ListRecoveringTurnsForSession :many
SELECT id, session_id, project_id, origin, input_json, status, revision,
       active_attempt_id, final_output_id, result_json, error,
       created_at, updated_at, completed_at, progressed_at
FROM turns
WHERE status = 'recovering' AND session_id = ?
ORDER BY created_at, id
LIMIT 256;

-- name: ClaimPortableRecovery :execrows
-- A running head has no final result yet. Its fenced reservation survives
-- ordinary phase checkpoints and is replaced only by terminal settlement.
UPDATE turns
SET result_json = json_object('portable_recovery_call', CAST(sqlc.arg(call_id) AS TEXT)),
    revision = revision + 1
WHERE id = sqlc.arg(turn_id) AND active_attempt_id = sqlc.arg(attempt_id)
  AND origin = 'user' AND status = 'running' AND COALESCE(result_json, '') = ''
  AND NOT EXISTS (
      SELECT 1 FROM invocation_receipts AS r WHERE r.session_id = turns.session_id
        AND (r.status = 'running' OR (r.status IN (
            -- codegen:InvocationStatus.settled_by_failure:start
            'error', 'interrupted'
            -- codegen:InvocationStatus.settled_by_failure:end
        ) AND r.invoked = 1
             AND r.lifecycle NOT IN (
                 -- codegen:InvocationLifecycle.no_effect:start
                 'read_only', 'ephemeral_control'
                 -- codegen:InvocationLifecycle.no_effect:end
             ) AND r.settled_at >= turns.created_at))
  );

-- name: LinkPortableReplacement :execrows
-- Link a screened tool call before dispatch. Its independent receipt owns invocation and effects.
UPDATE turns SET result_json = json_set(result_json, '$.portable_replacement', json(CAST(sqlc.arg(replacement) AS TEXT))),
    revision = revision + 1
WHERE id = sqlc.arg(turn_id) AND active_attempt_id = sqlc.arg(attempt_id) AND status = 'running'
  AND json_extract(result_json, '$.portable_recovery_call') = CAST(sqlc.arg(call_id) AS TEXT)
  AND json_type(result_json, '$.portable_replacement') IS NULL
  AND (CAST(sqlc.arg(progress_stamp) AS TEXT) = '' OR EXISTS (
    SELECT 1 FROM session_progress p WHERE p.session_id = turns.session_id AND p.updated_at = CAST(sqlc.arg(progress_stamp) AS TEXT)
  ));

-- name: ListUnpublishedTurnAttempts :many
-- Boot and explicitly fenced single-session repair share this query.
SELECT t.id AS turn_id, a.id AS attempt_id,
       CASE WHEN json_extract(NULLIF(t.result_json, ''), '$.portable_recovery_call') IS NOT NULL
            THEN 1 ELSE 0 END AS recovery_claimed,
       CASE WHEN json_extract(a.checkpoint_json, '$.provider_completed_attempt_id') = a.id
                 AND length(json_extract(a.checkpoint_json, '$.provider_completed_output_id')) > 0
            THEN 1 ELSE 0 END AS provider_completed
FROM turns t JOIN turn_attempts a ON a.turn_id = t.id AND a.id = t.active_attempt_id
WHERE (sqlc.arg(session_filter) = '' OR t.session_id = sqlc.arg(session_filter))
  AND t.origin = 'user' AND a.phase != 'finalizing'
  AND ((t.status = 'running' AND a.status = 'running')
       OR (t.status = 'recovering' AND a.status = 'interrupted'
           AND t.error = 'host stopped during turn execution'))
  AND (json_extract(NULLIF(t.result_json, ''), '$.portable_recovery_call') IS NOT NULL OR
       (a.phase = 'model' AND NOT EXISTS (
      SELECT 1 FROM model_outputs m
      WHERE m.turn_attempt_id = a.id AND m.session_id = t.session_id
        AND (json_extract(a.checkpoint_json, '$.provider_completed_output_id') IS NULL
             OR m.id = json_extract(a.checkpoint_json, '$.provider_completed_output_id'))
  )));

-- name: InterruptUnpublishedAttempt :execrows
UPDATE turn_attempts SET status = 'interrupted', error = sqlc.arg(reason),
    updated_at = sqlc.arg(stamp), completed_at = sqlc.arg(stamp)
WHERE id = sqlc.arg(attempt_id) AND turn_id = sqlc.arg(turn_id)
  AND phase != 'finalizing' AND status IN (
      -- codegen:TurnStatus.stoppable_attempt:start
      'running', 'interrupted'
      -- codegen:TurnStatus.stoppable_attempt:end
  );

-- name: InterruptUnpublishedTurn :execrows
UPDATE turns SET status = 'interrupted', error = sqlc.arg(reason), revision = revision + 1,
    updated_at = sqlc.arg(stamp), completed_at = sqlc.arg(stamp)
WHERE id = sqlc.arg(turn_id) AND active_attempt_id = sqlc.arg(attempt_id)
  AND status IN (
      -- codegen:TurnStatus.unpublished:start
      'running', 'recovering'
      -- codegen:TurnStatus.unpublished:end
  );

-- name: InterruptUnpublishedSubmissions :exec
UPDATE prompt_submissions SET status = 'interrupted', error = sqlc.arg(reason),
    completed_at = sqlc.arg(stamp)
WHERE status IN (
    -- codegen:PromptSubmissionStatus.pending:start
    'queued', 'running'
    -- codegen:PromptSubmissionStatus.pending:end
) AND EXISTS (
    SELECT 1 FROM turn_submissions ts JOIN turns t ON t.id = ts.turn_id
    WHERE ts.submission_id = prompt_submissions.id AND t.session_id = prompt_submissions.session_id
      AND t.id = sqlc.arg(turn_id) AND t.active_attempt_id = sqlc.arg(attempt_id)
);

-- name: CompletedPortableFollowupReceipt :one
-- Follow the current turn's action through progress bookkeeping, but never past
-- another human request, substantive reply, or different tool effect.
SELECT turn.session_id, turn.result_json, receipt.tool_name, receipt.id AS receipt_id
FROM turns turn
JOIN session_turn_heads head ON head.turn_id = turn.id AND head.session_id = turn.session_id
JOIN invocation_receipts receipt ON receipt.session_id = turn.session_id
    AND receipt.tool_call_id = json_extract(turn.result_json, '$.portable_replacement.tool_call_id')
JOIN messages result ON result.session_id = turn.session_id AND result.role = 'tool' AND result.origin = 'tool'
    AND json_extract(result.tool_result_json, '$.invocation.id') = receipt.id
    AND json_extract(result.tool_result_json, '$.tool_call_id') = receipt.tool_call_id
WHERE turn.id = sqlc.arg(turn_id) AND turn.active_attempt_id = sqlc.arg(attempt_id)
    AND turn.origin = 'user' AND turn.status = 'running'
    AND receipt.tool_name IN (sqlc.slice(portable_tools)) AND receipt.status = 'completed'
    AND receipt.invoked = 1 AND receipt.failure_code = ''
    AND NOT EXISTS (
        SELECT 1 FROM messages next WHERE next.session_id = turn.session_id AND next.ord > result.ord
          AND CASE next.role
            WHEN
              -- codegen:MessageRole=user:start
              'user'
              -- codegen:MessageRole=user:end
          THEN NOT (next.origin =
              -- codegen:MessageOrigin=host:start
              'host'
              -- codegen:MessageOrigin=host:end
          AND next.visibility =
              -- codegen:MessageVisibility=internal:start
              'internal'
              -- codegen:MessageVisibility=internal:end
          AND next.kind =
              -- codegen:MessageKind=coordinator_guidance:start
              'coordinator_guidance'
              -- codegen:MessageKind=coordinator_guidance:end
          )
            WHEN
              -- codegen:MessageRole=tool:start
              'tool'
              -- codegen:MessageRole=tool:end
          THEN COALESCE(json_extract(next.tool_result_json, '$.tool'), '') <> 'update_progress'
            WHEN
              -- codegen:MessageRole=assistant:start
              'assistant'
              -- codegen:MessageRole=assistant:end
          THEN next.draft_status <>
              -- codegen:DraftStatus=withdrawn:start
              'withdrawn'
              -- codegen:DraftStatus=withdrawn:end
          AND NOT (
                next.content = '' AND COALESCE(json_array_length(next.tool_calls_json), 0) > 0 AND NOT EXISTS (
                    SELECT 1 FROM json_each(next.tool_calls_json) calls
                    WHERE COALESCE(json_extract(calls.value, '$.name'), '') <> 'update_progress'
                )
            )
            ELSE FALSE
          END
    );
