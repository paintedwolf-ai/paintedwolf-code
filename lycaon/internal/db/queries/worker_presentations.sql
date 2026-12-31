-- name: RecordWorkerResultNotice :execrows
INSERT INTO worker_result_notices(message_id, result_id)
SELECT m.id, r.id
FROM messages m
JOIN worker_jobs j ON j.parent_session_id = m.session_id
JOIN worker_results r ON r.worker_job_id = j.id
JOIN worker_attempts a ON a.id = r.worker_attempt_id AND a.worker_job_id = j.id
WHERE m.id = sqlc.arg(message_id) AND j.id = sqlc.arg(job_id)
  AND r.id = sqlc.arg(result_id) AND a.attempt = sqlc.arg(attempt)
  AND NOT EXISTS (SELECT 1 FROM worker_result_presentations p WHERE p.result_id = r.id)
ON CONFLICT(result_id) DO UPDATE SET message_id = excluded.message_id
WHERE EXISTS (
 SELECT 1 FROM messages prior
 JOIN model_outputs o ON o.session_id = prior.session_id
 JOIN messages reply ON reply.id = o.message_id AND reply.session_id = prior.session_id
 WHERE prior.id = worker_result_notices.message_id AND reply.ord > prior.ord
);

-- name: ReadWorkerResultNotice :one
SELECT n.result_id
FROM worker_result_notices n
JOIN messages m ON m.id = n.message_id
WHERE m.session_id = sqlc.arg(session_id) AND n.message_id = sqlc.arg(message_id);

-- name: ReadWorkerPresentationOwner :one
SELECT j.id AS job_id, a.attempt, r.status, d.accounted_at, p.result_id AS presented,
       CAST(COALESCE(p.output_id, '') AS TEXT) AS output_id
FROM worker_results r
JOIN worker_jobs j ON j.id = r.worker_job_id
JOIN worker_attempts a ON a.id = r.worker_attempt_id AND a.worker_job_id = j.id
LEFT JOIN worker_result_dispositions d ON d.result_id = r.id
LEFT JOIN worker_result_presentations p ON p.result_id = r.id
WHERE r.id = sqlc.arg(result_id) AND j.parent_session_id = sqlc.arg(parent_session_id);

-- name: ReadWorkerResumeWinner :one
SELECT l.winner_json FROM wait_leases l
JOIN turn_submissions s ON s.submission_id = l.id
JOIN turn_attempts a ON a.turn_id = s.turn_id
WHERE l.session_id = sqlc.arg(session_id) AND l.id = sqlc.arg(lease_id)
  AND a.id = sqlc.arg(attempt_id) AND l.resume_delivered_at IS NOT NULL;

-- name: ReadWorkerSummaryMessage :one
SELECT CAST(COALESCE(CASE WHEN json_valid(m.worker_summary_json) THEN json_extract(m.worker_summary_json, '$.result_handle') END, '') AS TEXT) AS result_id,
       CAST(COALESCE(CASE WHEN json_valid(m.worker_summary_json) THEN json_extract(m.worker_summary_json, '$.worker_id') END, '') AS TEXT) AS job_id
FROM messages m
WHERE m.session_id = sqlc.arg(session_id)
  AND m.id = sqlc.arg(message_id)
  AND m.worker_summary_json IS NOT NULL
  AND m.worker_summary_json != '';

-- name: InsertWorkerResultPresentation :exec
INSERT INTO worker_result_presentations(result_id, output_id, notice_id, lease_id)
VALUES (sqlc.arg(result_id), sqlc.arg(output_id), sqlc.arg(notice_id), sqlc.arg(lease_id));

-- name: ListWorkerResultPresentations :many
SELECT p.result_id, p.notice_id, p.lease_id, r.worker_job_id, a.attempt
FROM worker_result_presentations p
JOIN worker_results r ON r.id = p.result_id
LEFT JOIN worker_attempts a ON a.id = r.worker_attempt_id AND a.worker_job_id = r.worker_job_id
WHERE p.output_id = sqlc.arg(output_id) ORDER BY p.result_id;

-- name: ReadCommittedWorkerPresentation :one
SELECT a.attempt, p.result_id AS presented
FROM worker_results r
JOIN worker_jobs j ON j.id = r.worker_job_id
LEFT JOIN worker_attempts a ON a.id = r.worker_attempt_id AND a.worker_job_id = j.id
LEFT JOIN worker_result_presentations p ON p.result_id = r.id
WHERE r.worker_job_id = sqlc.arg(job_id) AND j.parent_session_id = sqlc.arg(parent_session_id);

-- A rewound message showed nothing: its result counts as not presented.
-- name: DeleteWorkerPresentationsFromSessionOrd :exec
DELETE FROM worker_result_presentations
WHERE result_id IN (
    SELECT p.result_id
    FROM worker_jobs j
    JOIN worker_results r ON r.worker_job_id = j.id
    JOIN worker_result_presentations p ON p.result_id = r.id
    JOIN messages m ON m.session_id = j.parent_session_id
    WHERE j.parent_session_id = sqlc.arg(parent_session_id) AND m.ord >= sqlc.arg(ord)
      AND (m.id = p.notice_id
          OR (p.lease_id != '' AND m.worker_job_id = j.id AND m.worker_summary_json != ''))
);

-- A rewind that removes a round's dispatch also accounts for its result, so
-- nothing raises it again. An open decision or change still asks for an answer.
-- name: AccountWorkerResultsFromSessionOrd :exec
INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_operation_id, accounted_at)
SELECT r.result_id, r.worker_id, sqlc.arg(operation_id), sqlc.arg(accounted_at)
FROM messages m
JOIN worker_round_changes r ON r.job_id = CASE WHEN json_valid(m.tool_result_json) THEN json_extract(m.tool_result_json, '$.dispatch.worker_id') END
JOIN worker_jobs j ON j.id = r.job_id AND j.parent_session_id = m.session_id
LEFT JOIN worker_decisions d ON d.job_id = j.id
WHERE m.session_id = sqlc.arg(session_id) AND m.ord >= sqlc.arg(ord)
  AND r.settled_at IS NOT NULL AND r.result_id IS NOT NULL AND d.job_id IS NULL
  AND NOT (r.file_result AND COALESCE(r.change_state, '') = '')
ON CONFLICT (result_id) DO UPDATE SET
    accounted_operation_id = excluded.accounted_operation_id,
    accounted_at = excluded.accounted_at
WHERE worker_result_dispositions.accounted_at IS NULL;
