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

-- name: CloseSubmissionsOfEndedTurnsForSession :exec
UPDATE prompt_submissions
SET status = (
        SELECT turns.status
        FROM turn_submissions
        JOIN turns ON turns.id = turn_submissions.turn_id
        WHERE turn_submissions.submission_id = prompt_submissions.id
    ),
    result_json = (
        SELECT turns.result_json
        FROM turn_submissions
        JOIN turns ON turns.id = turn_submissions.turn_id
        WHERE turn_submissions.submission_id = prompt_submissions.id
    ),
    error = (
        SELECT turns.error
        FROM turn_submissions
        JOIN turns ON turns.id = turn_submissions.turn_id
        WHERE turn_submissions.submission_id = prompt_submissions.id
    ),
    completed_at = ?
WHERE prompt_submissions.session_id = ? AND prompt_submissions.status = 'running' AND EXISTS (
    SELECT 1
    FROM turn_submissions
    JOIN turns ON turns.id = turn_submissions.turn_id
    WHERE turn_submissions.submission_id = prompt_submissions.id
      AND turns.status NOT IN (
          -- codegen:TurnStatus.unpublished:start
          'running', 'recovering'
          -- codegen:TurnStatus.unpublished:end
      )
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
SET status = CASE WHEN continuation_handoff >= 0 AND origin IN (
    -- codegen:TurnOrigin.resumable:start
    'user', 'loop_wake', 'worker'
    -- codegen:TurnOrigin.resumable:end
) AND loss_recovered = 0 THEN 'recovering' ELSE 'interrupted' END,
    continuation_handoff = 0,
    revision = revision + 1, updated_at = ?,
    completed_at = CASE WHEN continuation_handoff >= 0 AND origin IN (
        -- codegen:TurnOrigin.resumable:start
        'user', 'loop_wake', 'worker'
        -- codegen:TurnOrigin.resumable:end
    ) AND loss_recovered = 0 THEN NULL ELSE ? END,
    error = 'host stopped during turn execution', stopped_by = 'app_loss', loss_recovered = 1
WHERE turns.session_id = ? AND turns.status = 'running';

-- name: ListRecoveringTurnsForSession :many
SELECT id, session_id, project_id, origin, input_json, status, revision,
       active_attempt_id, final_output_id, result_json, error,
       created_at, updated_at, completed_at, progressed_at, continuation_handoff, stopped_by, loss_recovered
FROM turns
WHERE status = 'recovering' AND session_id = ?
ORDER BY created_at, id
LIMIT 256;

-- name: ListUnpublishedTurnAttempts :many
-- Boot and explicitly fenced single-session repair share this query.
SELECT t.id AS turn_id, a.id AS attempt_id,
       CASE WHEN json_extract(a.checkpoint_json, '$.provider_completed_attempt_id') = a.id
                 AND length(json_extract(a.checkpoint_json, '$.provider_completed_output_id')) > 0
            THEN 1 ELSE 0 END AS provider_completed
FROM turns t JOIN turn_attempts a ON a.turn_id = t.id AND a.id = t.active_attempt_id
WHERE (sqlc.arg(session_filter) = '' OR t.session_id = sqlc.arg(session_filter))
  AND t.origin = 'user' AND a.phase = 'model'
  AND ((t.status = 'running' AND a.status = 'running')
       OR (t.status = 'recovering' AND a.status = 'interrupted'
           AND t.stopped_by = 'app_loss'))
  AND NOT EXISTS (
      SELECT 1 FROM model_outputs m
      WHERE m.turn_attempt_id = a.id AND m.session_id = t.session_id
        AND (json_extract(a.checkpoint_json, '$.provider_completed_output_id') IS NULL
             OR m.id = json_extract(a.checkpoint_json, '$.provider_completed_output_id'))
  );

-- A canceled prompt never runs again, so neither does the turn it had opened.
-- name: InterruptTurnsOfCanceledSubmissions :exec
UPDATE turns
SET status = 'interrupted', error = 'stopped before it ran again', revision = revision + 1,
    updated_at = sqlc.arg(stamp), completed_at = sqlc.arg(stamp)
WHERE status = 'recovering' AND EXISTS (
    SELECT 1
    FROM turn_submissions
    JOIN prompt_submissions ON prompt_submissions.id = turn_submissions.submission_id
    WHERE turn_submissions.turn_id = turns.id AND prompt_submissions.status = 'canceled'
);

-- name: InterruptUnpublishedAttempt :execrows
UPDATE turn_attempts SET status = 'interrupted', error = sqlc.arg(reason),
    updated_at = sqlc.arg(stamp), completed_at = sqlc.arg(stamp)
WHERE id = sqlc.arg(attempt_id) AND turn_id = sqlc.arg(turn_id)
  AND phase = 'model' AND status IN (
      -- codegen:TurnStatus.stoppable_attempt:start
      'running', 'interrupted'
      -- codegen:TurnStatus.stoppable_attempt:end
  );

-- name: InterruptUnpublishedTurn :execrows
UPDATE turns SET status = 'interrupted', stopped_by = 'app_loss', error = sqlc.arg(reason), revision = revision + 1,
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

-- name: ListTurnReceipts :many
SELECT opening.submission_id FROM turn_submissions member
JOIN turn_submissions opening ON opening.turn_id = member.turn_id
WHERE member.submission_id = ? ORDER BY opening.position;


