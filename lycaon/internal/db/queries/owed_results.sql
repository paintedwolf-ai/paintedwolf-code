-- Results a session has not been shown. A row opens with its fact and closes
-- with the message that shows it, each in the same transaction.

-- name: OpenOwedResult :exec
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at, starts_turn)
VALUES (sqlc.arg(session_id), sqlc.arg(kind), sqlc.arg(source_id), sqlc.arg(attempt), sqlc.arg(opened_at), sqlc.arg(starts_turn))
ON CONFLICT (session_id, kind, source_id, attempt) DO NOTHING;

-- name: OpenOwedWorkerResult :exec
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at, checklist_waits)
VALUES (sqlc.arg(session_id), 'worker_result', sqlc.arg(source_id), sqlc.arg(attempt), sqlc.arg(opened_at), EXISTS (
    SELECT 1 FROM session_progress_items step WHERE step.session_id = sqlc.arg(session_id) AND step.state = 'pending'
))
ON CONFLICT (session_id, kind, source_id, attempt) DO NOTHING;

-- The results a session's checklist waits for, until the session accounts for
-- them.
-- name: ListChecklistResults :many
SELECT job.id AS job_id, res.id AS result_id, worker.name AS worker_name, job.agent_type, job.brief,
       CAST(COALESCE(CASE WHEN json_valid(job.result_json) THEN json_extract(job.result_json, '$.status') END, '') AS TEXT) AS status,
       CAST(COALESCE(CASE WHEN json_valid(job.result_json) THEN json_extract(job.result_json, '$.summary') END, '') AS TEXT) AS summary,
       CAST(owed.closed_ref IS NOT NULL AS INTEGER) AS shown
FROM owed_results owed
JOIN worker_jobs job ON job.id = owed.source_id AND job.attempt = owed.attempt
JOIN worker_rounds this_round ON this_round.job_id = job.id AND this_round.settled_at IS NOT NULL
JOIN workers worker ON worker.id = this_round.worker_id
JOIN worker_results res ON res.worker_job_id = job.id
LEFT JOIN worker_result_dispositions disposition ON disposition.result_id = res.id
WHERE owed.session_id = sqlc.arg(session_id) AND owed.kind = 'worker_result' AND owed.checklist_waits = 1
  AND disposition.accounted_at IS NULL
ORDER BY owed.opened_at, owed.source_id;

-- A rewind clears the checklist, so it waits for nothing any more.
-- name: ClearChecklistResults :exec
UPDATE owed_results SET checklist_waits = 0
WHERE session_id = sqlc.arg(session_id) AND checklist_waits = 1;

-- A question asked in place of an earlier one of the same attempt is owed again,
-- whether or not the earlier one was shown.
-- name: OpenOwedQuestion :exec
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at, starts_turn)
VALUES (sqlc.arg(session_id), 'worker_question', sqlc.arg(source_id), sqlc.arg(attempt), sqlc.arg(opened_at), 1)
ON CONFLICT (session_id, kind, source_id, attempt) DO UPDATE
SET opened_at = excluded.opened_at, starts_turn = 1, closed_at = NULL, closed_ref = NULL;

-- name: OpenOwedScanResults :exec
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at)
SELECT binding.session_id, 'scan', binding.scan_id, 0, sqlc.arg(opened_at)
FROM session_scan_bindings binding WHERE binding.scan_id = sqlc.arg(scan_id)
ON CONFLICT (session_id, kind, source_id, attempt) DO NOTHING;

-- name: CloseOwedResult :execrows
UPDATE owed_results
SET closed_at = sqlc.arg(closed_at), closed_ref = sqlc.arg(closed_ref)
WHERE session_id = sqlc.arg(session_id) AND kind = sqlc.arg(kind) AND source_id = sqlc.arg(source_id)
  AND attempt = sqlc.arg(attempt) AND closed_at IS NULL;

-- The watch a command was handed off with has nothing left to tell once the
-- session is owed no end of the command.
-- name: SettleShownCommandWatch :exec
UPDATE watch_matches
SET reservation_state = 'delivered', retained_ref = COALESCE(NULLIF(retained_ref, ''), sqlc.arg(shown_by))
WHERE reservation_state = 'pending'
  AND watch_id IN (
      SELECT watch.watch_id FROM watch_registrations watch
      WHERE watch.session_id = sqlc.arg(session_id) AND watch.derived_command_handle = sqlc.arg(handle)
        AND NOT EXISTS (
            SELECT 1 FROM owed_results owed
            WHERE owed.session_id = watch.session_id AND owed.kind = 'process'
              AND owed.source_id = watch.derived_command_handle AND owed.closed_at IS NULL
        )
  );

-- An answered or withdrawn question is no longer owed.
-- name: WithdrawOwedQuestion :exec
DELETE FROM owed_results
WHERE kind = 'worker_question' AND source_id = sqlc.arg(worker_job_id) AND closed_at IS NULL;

-- name: SetOwedWatchFiresWake :exec
UPDATE owed_results SET starts_turn = sqlc.arg(starts_turn)
WHERE owed_results.kind = 'watch_fire' AND owed_results.closed_at IS NULL AND owed_results.source_id IN (
    SELECT fire.presentation_id FROM watch_query_deliveries fire WHERE fire.watch_id = sqlc.arg(watch_id)
);

-- name: WithdrawOwedWatchFire :exec
DELETE FROM owed_results
WHERE kind = 'watch_fire' AND source_id = sqlc.arg(presentation_id) AND closed_at IS NULL;

-- name: WithdrawOwedWatchFires :exec
DELETE FROM owed_results
WHERE owed_results.kind = 'watch_fire' AND owed_results.source_id IN (
    SELECT fire.presentation_id FROM watch_query_deliveries fire WHERE fire.watch_id = sqlc.arg(watch_id)
);

-- An open row with what decides how it is shown and whether it starts a turn:
-- the worker and round it settled, whether the host finished its own steps for
-- it, and whether it can be shown: a question cannot be answered before the turn
-- that asked it has ended. After a person stops a session, nothing starts by itself until the
-- person writes again.
-- name: ListOpenOwedResults :many
SELECT owed.kind, owed.source_id, owed.attempt, owed.opened_at,
       CAST(owed.starts_turn = 1 AND NOT EXISTS (
           SELECT 1 FROM watch_session_state stop WHERE stop.session_id = owed.session_id AND stop.stopped_at IS NOT NULL
       ) AS INTEGER) AS starts_turn,
       CAST(COALESCE(this_round.worker_id, '') AS TEXT) AS worker_id,
       CAST(COALESCE(this_round.ordinal, 0) AS INTEGER) AS round_ordinal,
       CAST(COALESCE(fire.handle, '') AS TEXT) AS watch_handle,
       CAST(EXISTS (
           SELECT 1 FROM worker_current_outcomes outcome
           WHERE outcome.worker_job_id = owed.source_id AND outcome.delivered_at IS NOT NULL
       ) AS INTEGER) AS outcome_handled,
       CAST(owed.kind != 'worker_question' OR NOT EXISTS (
           SELECT 1 FROM worker_jobs asking WHERE asking.id = owed.source_id AND asking.hold_reason != 'decision'
       ) AS INTEGER) AS showable
FROM owed_results owed
LEFT JOIN worker_rounds this_round
  ON this_round.job_id = owed.source_id
LEFT JOIN watch_query_deliveries fire
  ON fire.presentation_id = owed.source_id AND owed.kind = 'watch_fire'
WHERE owed.session_id = ? AND owed.closed_at IS NULL
ORDER BY owed.opened_at, owed.kind, owed.source_id, owed.attempt;

-- name: ListSessionsOwedTurn :many
SELECT DISTINCT owed.session_id FROM owed_results owed
WHERE owed.closed_at IS NULL AND owed.starts_turn = 1 AND NOT EXISTS (
    SELECT 1 FROM watch_session_state stop WHERE stop.session_id = owed.session_id AND stop.stopped_at IS NOT NULL
)
ORDER BY owed.session_id;

-- name: ListSessionsOwedScan :many
SELECT session_id FROM owed_results
WHERE kind = 'scan' AND source_id = sqlc.arg(scan_id) AND closed_at IS NULL
ORDER BY session_id;

-- A rewind drops every owed row, open or closed, whose work started at or after
-- the rewind anchor. A round a worker began by itself starts with the worker's
-- first round.
-- name: DeleteOwedResultsCutByRewind :exec
DELETE FROM owed_results
WHERE owed_results.session_id = sqlc.arg(session_id)
  AND (SELECT anchor.created_at FROM session_entries anchor
       WHERE anchor.session_id = sqlc.arg(session_id) AND anchor.ord = sqlc.arg(anchor_ord)) <= CASE owed_results.kind
      WHEN 'scan' THEN (
          SELECT binding.created_at FROM session_scan_bindings binding
          WHERE binding.session_id = owed_results.session_id AND binding.scan_id = owed_results.source_id)
      WHEN 'worker_question' THEN (
          SELECT CASE WHEN job.source_tool_call_id != '' THEN job.created_at ELSE COALESCE((
              SELECT first_round.created_at FROM worker_rounds this_round
              JOIN worker_rounds first_round ON first_round.worker_id = this_round.worker_id AND first_round.ordinal = 1
              WHERE this_round.job_id = job.id), job.created_at) END
          FROM worker_jobs job WHERE job.id = owed_results.source_id)
      WHEN 'worker_result' THEN (
          SELECT CASE WHEN job.source_tool_call_id != '' THEN job.created_at ELSE COALESCE((
              SELECT first_round.created_at FROM worker_rounds this_round
              JOIN worker_rounds first_round ON first_round.worker_id = this_round.worker_id AND first_round.ordinal = 1
              WHERE this_round.job_id = job.id), job.created_at) END
          FROM worker_jobs job WHERE job.id = owed_results.source_id)
      WHEN 'process' THEN (
          SELECT run.started_at FROM process_runs run
          WHERE run.handle = owed_results.source_id AND run.attempt = owed_results.attempt)
      -- A subscription outlives a rewind, so its fires stay owed.
      WHEN 'watch_fire' THEN ''
      END;

-- A rewind that cuts the message showing a result, after rows whose start was
-- cut have been removed, leaves the session waiting for it again without
-- starting a turn.
-- name: ReopenOwedResultsForRewind :exec
UPDATE owed_results
SET closed_at = NULL, closed_ref = NULL, starts_turn = 0
WHERE owed_results.session_id = sqlc.arg(session_id)
  AND owed_results.closed_ref IN (
      SELECT cut.id FROM session_entries cut
      WHERE cut.session_id = sqlc.arg(session_id) AND cut.ord >= sqlc.arg(anchor_ord)
  );

-- A scan bound at or after the rewind anchor belongs to the cut history, so
-- finishing after the rewind must not open an owed row for this session.
-- name: DeleteSessionScanBindingsCutByRewind :exec
DELETE FROM session_scan_bindings
WHERE session_scan_bindings.session_id = sqlc.arg(session_id)
  AND session_scan_bindings.created_at >= (
      SELECT anchor.created_at FROM session_entries anchor
      WHERE anchor.session_id = sqlc.arg(session_id) AND anchor.ord = sqlc.arg(anchor_ord)
  );

-- Whether the session was ever owed the job's result: a job its coordinator
-- stopped was not.
-- name: OwedJobRecorded :one
SELECT CAST(EXISTS (
    SELECT 1 FROM owed_results
    WHERE session_id = sqlc.arg(session_id) AND source_id = sqlc.arg(worker_job_id)
) AS INTEGER);

-- The message that showed the finish a source had reached by a time; null while
-- it is owed.
-- name: OwedResultRefAt :one
SELECT closed_ref FROM owed_results
WHERE session_id = sqlc.arg(session_id) AND kind = sqlc.arg(kind) AND source_id = sqlc.arg(source_id)
  AND opened_at <= sqlc.arg(at)
ORDER BY attempt DESC LIMIT 1;
