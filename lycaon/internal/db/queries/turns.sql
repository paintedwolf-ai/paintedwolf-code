-- Durable turn execution and model-output projection.

-- name: FindRecoverableTurnByWorkerJob :one
SELECT turns.id
FROM turns
JOIN worker_turns ON worker_turns.turn_id = turns.id
WHERE worker_turns.worker_job_id = ?
  AND turns.origin = ?
  AND turns.status IN (
      -- codegen:TurnStatus.resumable:start
      'recovering', 'failed', 'interrupted'
      -- codegen:TurnStatus.resumable:end
  )
ORDER BY turns.created_at DESC, turns.id DESC
LIMIT 1;

-- name: FindRecoveringTurnBySubmission :one
SELECT turns.id
FROM turns
JOIN turn_submissions ON turn_submissions.turn_id = turns.id
WHERE turn_submissions.submission_id = ? AND turns.status = 'recovering';

-- What each pending prompt opened: its turn, which every message of several
-- prompts has, or the message stored under its own id. Empty when it opened
-- nothing yet.
-- name: ListPendingPromptOpenings :many
SELECT receipt.id, receipt.project_id, receipt.status, receipt.input_json,
       CAST(COALESCE(member.turn_id, message.id, '') AS TEXT) AS opening,
       CAST(COALESCE(turns.status, '') AS TEXT) AS turn_status
FROM prompt_submissions receipt
LEFT JOIN turn_submissions member ON member.submission_id = receipt.id
LEFT JOIN turns ON turns.id = member.turn_id
LEFT JOIN messages message ON message.session_id = receipt.session_id AND message.id = receipt.id
WHERE receipt.session_id = ? AND receipt.status IN (
    -- codegen:PromptSubmissionStatus.pending:start
    'queued', 'running'
    -- codegen:PromptSubmissionStatus.pending:end
) AND receipt.origin = 'user'
ORDER BY member.position, receipt.admission_seq;

-- name: InsertTurn :exec
INSERT INTO turns (
    id, session_id, project_id, origin, input_json, status, revision,
    active_attempt_id, created_at, updated_at, progressed_at
) VALUES (?, ?, ?, ?, ?, 'running', 1, ?, ?, ?, ?);

-- name: InsertTurnAttempt :exec
INSERT INTO turn_attempts (
    id, turn_id, attempt, status, phase, checkpoint_json, started_at, updated_at
) VALUES (?, ?, ?, 'running', 'preparing', '{}', ?, ?);

-- name: LinkTurnSubmission :exec
INSERT INTO turn_submissions (turn_id, submission_id, position)
VALUES (?, ?, ?);

-- name: LinkWorkerTurn :exec
INSERT INTO worker_turns (worker_job_id, turn_id) VALUES (?, ?);

-- name: GetTurn :one
SELECT id, session_id, project_id, origin, input_json, status, revision,
       active_attempt_id, final_output_id, result_json, error,
       created_at, updated_at, completed_at, progressed_at, continuation_handoff, stopped_by, loss_recovered
FROM turns
WHERE id = ?;

-- name: NextTurnAttempt :one
SELECT COALESCE(MAX(attempt), 0) + 1 FROM turn_attempts WHERE turn_id = ?;

-- name: ResumeTurn :execrows
UPDATE turns
SET status = 'running', continuation_handoff = 0, revision = revision + 1, active_attempt_id = ?,
    error = '', updated_at = ?, completed_at = NULL, stopped_by = '',
    loss_recovered = CASE WHEN status = 'recovering' THEN loss_recovered ELSE 0 END
WHERE id = ? AND status IN (
    -- codegen:TurnStatus.resumable:start
    'recovering', 'failed', 'interrupted'
    -- codegen:TurnStatus.resumable:end
);

-- name: CheckpointTurnAttempt :execrows
UPDATE turn_attempts SET phase = ?, checkpoint_json = ?, updated_at = ?
WHERE id = ? AND turn_id = ? AND status = 'running';

-- name: TouchCheckpointedTurn :execrows
UPDATE turns SET revision = revision + 1, updated_at = ?, progressed_at = ?
WHERE id = ? AND active_attempt_id = ? AND status = 'running';

-- name: TouchTurnProgress :execrows
UPDATE turns SET progressed_at = ? WHERE id = ? AND status = 'running';

-- name: InsertModelOutput :exec
INSERT INTO model_outputs (
    id, turn_attempt_id, session_id, project_id, iteration, message_id, provider_id,
    model, content_blob_sha256, finish_reason, created_at, settled_at, scripted
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO NOTHING;

-- name: GetModelOutput :one
SELECT * FROM model_outputs
WHERE id = ?;

-- name: ListSessionModelOutputs :many
SELECT id, turn_attempt_id, session_id, project_id, iteration, scripted, message_id, provider_id,
       model, content_blob_sha256, finish_reason, created_at, settled_at
FROM model_outputs
WHERE session_id = ?
ORDER BY settled_at, id;

-- name: MaxSettledModelOutputIteration :one
SELECT CAST(COALESCE(MAX(iteration), 0) AS INTEGER) AS max_iteration
FROM model_outputs
WHERE turn_attempt_id = ?;

-- name: ListPendingModelOutputs :many
SELECT output.*
FROM model_outputs output
LEFT JOIN model_output_projections projection ON projection.model_output_id = output.id
WHERE projection.model_output_id IS NULL
ORDER BY output.settled_at, output.id
LIMIT 256;

-- name: ListPendingModelOutputsForSession :many
SELECT output.*
FROM model_outputs output
LEFT JOIN model_output_projections projection ON projection.model_output_id = output.id
WHERE output.session_id = ? AND projection.model_output_id IS NULL
ORDER BY output.settled_at, output.id
LIMIT 256;

-- A live draft without a settled model output holds no response.
-- name: ListUnsettledLiveDrafts :many
SELECT message.id
FROM messages message
WHERE message.session_id = ? AND message.draft_status = 'live'
  AND NOT EXISTS (
    SELECT 1 FROM model_outputs output
    WHERE output.session_id = message.session_id AND output.message_id = message.id
  )
ORDER BY message.ord;

-- name: GetWorkerJobForTurnAttempt :one
SELECT worker_turn.worker_job_id
FROM turn_attempts attempt
JOIN worker_turns worker_turn ON worker_turn.turn_id = attempt.turn_id
WHERE attempt.id = ?;

-- name: MarkModelOutputProjected :execrows
INSERT INTO model_output_projections (model_output_id, message_seq, projected_at)
SELECT output.id, message.seq, ?
FROM model_outputs output
JOIN messages message ON message.id = output.message_id
WHERE output.id = ? AND message.seq > 0
ON CONFLICT(model_output_id) DO UPDATE SET
    message_seq = excluded.message_seq,
    projected_at = excluded.projected_at;

-- name: FinishTurnAttempt :execrows
UPDATE turn_attempts
SET status = sqlc.arg(status),
    phase = CASE WHEN sqlc.arg(status) = 'complete' THEN 'complete' ELSE phase END,
    error = sqlc.arg(error), updated_at = sqlc.arg(updated_at), completed_at = sqlc.arg(completed_at)
WHERE id = sqlc.arg(id) AND turn_id = sqlc.arg(turn_id) AND status = 'running';

-- name: FinishTurnHead :execrows
UPDATE turns
SET status = sqlc.arg(status),
    continuation_handoff = CASE
        WHEN sqlc.arg(status) = 'interrupted' AND sqlc.arg(continuation_handoff) != 0 AND continuation_handoff >= 0
        THEN 1 ELSE 0 END,
    revision = revision + 1,
    final_output_id = NULLIF(sqlc.arg(final_output_id), ''),
    result_json = NULLIF(sqlc.arg(result_json), ''), error = sqlc.arg(error),
    updated_at = sqlc.arg(updated_at), completed_at = sqlc.arg(completed_at),
    stopped_by = sqlc.arg(stopped_by),
    progressed_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND active_attempt_id = sqlc.arg(active_attempt_id) AND status = 'running';

-- name: CompleteFinalizingTurns :exec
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
WHERE status = 'running' AND EXISTS (
    SELECT 1 FROM turn_attempts
    WHERE turn_attempts.id = turns.active_attempt_id
      AND turn_attempts.status = 'running' AND turn_attempts.phase = 'finalizing'
);

-- name: CompleteFinalizingTurnAttempts :exec
UPDATE turn_attempts
SET status = 'complete', phase = 'complete', error = '', updated_at = ?, completed_at = ?
WHERE status = 'running' AND phase = 'finalizing'
  AND EXISTS (
      SELECT 1 FROM turns
      WHERE turns.active_attempt_id = turn_attempts.id AND turns.status = 'complete'
  );

-- name: CloseSubmissionsOfEndedTurns :exec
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
WHERE status = 'running' AND EXISTS (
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

-- name: InterruptRunningTurnAttempts :exec
UPDATE turn_attempts
SET status = 'interrupted', error = 'host stopped during turn execution',
    updated_at = ?, completed_at = ?
WHERE status = 'running';

-- A turn the app lost runs again once; a turn lost again while recovered waits
-- for the person. A closeout or grounding turn belongs to its worker job's
-- claim, which runs it again. The app's own exit interrupted the last host turn
-- on purpose, so that one always continues.
-- name: RecoverRunningTurns :exec
UPDATE turns
SET status = CASE WHEN status = 'interrupted' OR (continuation_handoff >= 0 AND loss_recovered = 0 AND origin IN (
    -- codegen:TurnOrigin.resumable:start
    'user', 'loop_wake', 'worker'
    -- codegen:TurnOrigin.resumable:end
)) THEN 'recovering' ELSE 'interrupted' END,
    continuation_handoff = 0,
    revision = revision + 1, updated_at = ?,
    completed_at = CASE WHEN status = 'interrupted' OR (continuation_handoff >= 0 AND loss_recovered = 0 AND origin IN (
        -- codegen:TurnOrigin.resumable:start
        'user', 'loop_wake', 'worker'
        -- codegen:TurnOrigin.resumable:end
    )) THEN NULL ELSE ? END,
    error = 'host stopped during turn execution',
    stopped_by = CASE WHEN status = 'running' THEN 'app_loss' ELSE stopped_by END,
    loss_recovered = CASE WHEN status = 'running' THEN 1 ELSE loss_recovered END
WHERE status = 'running'
   OR (origin = 'loop_wake' AND status = 'interrupted' AND stopped_by = 'app_exit'
       AND EXISTS (SELECT 1 FROM session_turn_heads head WHERE head.turn_id = turns.id));

-- name: ListRecoveringTurns :many
SELECT id, session_id, project_id, origin, input_json, status, revision,
       active_attempt_id, final_output_id, result_json, error,
       created_at, updated_at, completed_at, progressed_at, continuation_handoff, stopped_by, loss_recovered
FROM turns
WHERE status = 'recovering'
ORDER BY created_at, id
LIMIT 256;

-- name: DeleteTurnsFromSessionOrd :exec
DELETE FROM turns
WHERE turns.session_id = sqlc.arg(target_session_id) AND turns.id IN (
    SELECT submission.turn_id
    FROM turn_submissions submission
    JOIN messages message ON message.id = submission.submission_id
    WHERE message.session_id = sqlc.arg(target_session_id) AND message.ord >= sqlc.arg(ord)
    UNION
    SELECT attempt.turn_id
    FROM model_outputs output
    JOIN messages message ON message.id = output.message_id
    JOIN turn_attempts attempt ON attempt.id = output.turn_attempt_id
    WHERE output.session_id = sqlc.arg(target_session_id)
      AND message.session_id = sqlc.arg(target_session_id) AND message.ord >= sqlc.arg(ord)
);

-- name: GetLatestTurnHeadState :one
SELECT turn.status, turn.continuation_handoff FROM session_turn_heads head
JOIN turns turn ON turn.id = head.turn_id
WHERE head.session_id = ?;

-- A job whose turn the app lost twice is not claimed again.
-- name: WorkerJobTurnLostAgain :one
SELECT EXISTS (
    SELECT 1 FROM worker_turns link JOIN turns turn ON turn.id = link.turn_id
    WHERE link.worker_job_id = ? AND turn.origin = 'worker'
      AND turn.status = 'interrupted' AND turn.stopped_by = 'app_loss'
);

-- name: GetLatestTurnState :one
SELECT turn.status, turn.origin, turn.stopped_by FROM session_turn_heads head
JOIN turns turn ON turn.id = head.turn_id
WHERE head.session_id = ?;

-- name: ClearSessionHeadContinuationHandoff :exec
UPDATE turns
SET continuation_handoff = CASE WHEN status = 'running' THEN -1 ELSE 0 END
WHERE id = (SELECT head.turn_id FROM session_turn_heads head WHERE head.session_id = ?)
  AND (continuation_handoff != 0 OR status = 'running');

-- name: GetLatestCompletedTurnOutcome :one
SELECT turn.completed_at, turn.result_json FROM session_turn_heads head
JOIN turns turn ON turn.id = head.turn_id
WHERE head.session_id = ? AND turn.status = 'complete' AND turn.completed_at IS NOT NULL
  AND turn.result_json IS NOT NULL AND turn.result_json <> '';
