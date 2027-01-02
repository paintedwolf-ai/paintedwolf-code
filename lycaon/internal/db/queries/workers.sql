-- name: InsertWorker :exec
INSERT INTO workers (
    id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
    delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
    blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
    results_ahead, operation_id, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetWorker :one
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE id = ?;

-- name: ResolveHistoryWorkerID :one
WITH candidates(worker_id, priority) AS (
    SELECT worker_id, 1 FROM worker_rounds WHERE job_id = sqlc.arg(identity)
    UNION ALL
    SELECT id, 2 FROM workers WHERE id = sqlc.arg(identity)
    UNION ALL
    SELECT id, 3 FROM workers WHERE child_session_id = sqlc.arg(identity)
)
SELECT w.id FROM candidates c JOIN workers w ON w.id = c.worker_id
WHERE w.session_id = sqlc.arg(session_id)
ORDER BY c.priority LIMIT 1;

-- name: GetWorkerByName :one
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE session_id = ? AND name = ?;

-- name: ListSessionWorkers :many
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE session_id = ? ORDER BY created_at, id;

-- name: ListWorkflowRunWorkers :many
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE workflow_run_id = ? ORDER BY created_at, id;

-- name: ListSessionBlueprintWorkers :many
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE session_id = ? AND blueprint_path = ? ORDER BY created_at, id;

-- name: UpdatePlannedWorker :execrows
UPDATE workers
SET agent_type = sqlc.arg(agent_type),
    scope_mode = sqlc.arg(scope_mode),
    charter_json = sqlc.arg(charter_json),
    workflow_run_id = sqlc.narg(workflow_run_id),
    workflow_phase = sqlc.arg(workflow_phase),
    blueprint_revision = sqlc.arg(blueprint_revision),
    base_sha = sqlc.arg(base_sha),
    files_json = sqlc.arg(files_json),
    criteria_json = sqlc.arg(criteria_json),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
  AND closed_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_rounds WHERE worker_rounds.worker_id = workers.id);

-- name: CountSessionWorkersByAgent :one
SELECT COUNT(*) FROM workers WHERE session_id = ? AND agent_type = ?;

-- name: CloseWorker :execrows
UPDATE workers SET closed_at = sqlc.arg(closed_at), closed_reason = sqlc.arg(closed_reason), updated_at = sqlc.arg(closed_at)
WHERE id = sqlc.arg(id) AND closed_at IS NULL;

-- name: ClosePlannedRunWorkers :exec
UPDATE workers SET closed_at = sqlc.arg(closed_at), closed_reason = sqlc.arg(closed_reason), updated_at = sqlc.arg(closed_at)
WHERE workflow_run_id = sqlc.arg(workflow_run_id) AND closed_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_rounds WHERE worker_rounds.worker_id = workers.id);

-- name: AllocateWorkerRoundOrdinal :one
UPDATE workers SET next_round_ordinal = next_round_ordinal + 1, updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING next_round_ordinal - 1 AS ordinal;

-- name: AllocateWorkerMessageSeq :one
UPDATE workers SET next_message_seq = next_message_seq + 1, updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
RETURNING next_message_seq - 1 AS seq;

-- name: InsertWorkerRound :exec
INSERT INTO worker_rounds (
    worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq,
    execution_target, review_subject_json, operation_id, created_at, brief, started_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: BindWorkerRoundStart :exec
UPDATE worker_rounds
SET start_checkpoint_id = sqlc.narg(start_checkpoint_id),
    preparation_generation = COALESCE((
        SELECT MAX(p.generation) FROM worker_workspace_preparations p
        WHERE p.worker_id = worker_rounds.worker_id AND p.preparation_ref = CAST(sqlc.arg(preparation_ref) AS TEXT)
    ), 0)
WHERE job_id = sqlc.arg(job_id) AND EXISTS (
    SELECT 1 FROM worker_jobs j WHERE j.id = worker_rounds.job_id AND COALESCE(j.workspace_relpath, '') = ''
);

-- name: GetUnsettledWorkerRound :one
SELECT worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq,
       execution_target, review_subject_json, operation_id, created_at, settled_at, checkpoint_id, start_checkpoint_id, preparation_generation, legacy_folder_holders, brief,
       started_by, next_round, next_refused, next_refused_detail
FROM worker_rounds WHERE worker_id = ? AND settled_at IS NULL;

-- name: GetWorkerRound :one
SELECT worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq,
       execution_target, review_subject_json, operation_id, created_at, settled_at, checkpoint_id, start_checkpoint_id, preparation_generation, legacy_folder_holders, brief,
       started_by, next_round, next_refused, next_refused_detail
FROM worker_rounds WHERE worker_id = ? AND ordinal = ?;

-- name: GetLatestWorkerRound :one
SELECT worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq,
       execution_target, review_subject_json, operation_id, created_at, settled_at, checkpoint_id, start_checkpoint_id, preparation_generation, legacy_folder_holders, brief,
       started_by, next_round, next_refused, next_refused_detail
FROM worker_rounds WHERE worker_id = ? ORDER BY ordinal DESC LIMIT 1;

-- name: GetWorkerRoundByJob :one
SELECT worker_id, ordinal, job_id, instruction_first_seq, instruction_last_seq,
       execution_target, review_subject_json, operation_id, created_at, settled_at, checkpoint_id, start_checkpoint_id, preparation_generation, legacy_folder_holders, brief,
       started_by, next_round, next_refused, next_refused_detail
FROM worker_rounds WHERE job_id = ?;

-- name: ReadWorkerRoundByJob :one
SELECT r.changed, r.file_result,
       r.worker_id, r.ordinal, r.job_id, r.instruction_first_seq, r.instruction_last_seq,
       r.execution_target, r.review_subject_json, r.operation_id, r.created_at, r.settled_at, r.checkpoint_id, r.start_checkpoint_id, r.legacy_folder_holders, r.brief,
       r.started_by, r.next_round, r.next_refused, r.next_refused_detail,
       COALESCE(r.result_id, '') AS result_id
FROM worker_round_changes r
WHERE r.job_id = ?;

-- name: ListWorkerRounds :many
SELECT r.changed, r.file_result,
       r.worker_id, r.ordinal, r.job_id, r.instruction_first_seq, r.instruction_last_seq,
       r.execution_target, r.review_subject_json, r.operation_id, r.created_at, r.settled_at, r.checkpoint_id, r.start_checkpoint_id, r.legacy_folder_holders, r.brief,
       r.started_by, r.next_round, r.next_refused, r.next_refused_detail,
       COALESCE(r.result_id, '') AS result_id
FROM worker_round_changes r
WHERE r.worker_id = ? ORDER BY r.ordinal;

-- name: SettleWorkerRoundByJob :execrows
UPDATE worker_rounds
SET settled_at = sqlc.arg(settled_at),
    checkpoint_id = CASE
        WHEN CAST(sqlc.arg(checkpoint_id) AS TEXT) = '' AND EXISTS (
            SELECT 1 FROM worker_jobs j
            WHERE j.id = worker_rounds.job_id AND COALESCE(j.workspace_baseline_id, '') != ''
        ) THEN NULL
        ELSE CAST(sqlc.arg(checkpoint_id) AS TEXT)
    END,
    legacy_folder_holders = CASE
        WHEN CAST(sqlc.arg(checkpoint_id) AS TEXT) = '' AND EXISTS (
            SELECT 1 FROM worker_jobs j
            WHERE j.id = worker_rounds.job_id AND COALESCE(j.workspace_baseline_id, '') != ''
        ) THEN (
            SELECT COUNT(*) FROM worker_jobs other
            WHERE other.workspace_relpath = NULLIF((SELECT workspace_relpath FROM worker_jobs WHERE id = worker_rounds.job_id), '')
        )
        ELSE NULL
    END,
    next_round = sqlc.narg(next_round),
    next_refused = sqlc.arg(next_refused),
    next_refused_detail = sqlc.arg(next_refused_detail)
WHERE job_id = sqlc.arg(job_id) AND settled_at IS NULL;

-- name: InsertWorkerMessage :exec
INSERT INTO worker_messages (
    id, worker_id, seq, sender_role, sender_id, recipient_role, kind, round_ordinal,
    body, artifact_ref, needs_reply, operation_id, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetWorkerMessageBySeq :one
SELECT id, worker_id, seq, sender_role, sender_id, recipient_role, kind, round_ordinal,
       body, artifact_ref, needs_reply, operation_id, created_at
FROM worker_messages
WHERE worker_id = sqlc.arg(worker_id) AND seq = sqlc.arg(seq);

-- name: ListOutstandingWorkerMessages :many
SELECT m.id, m.worker_id, m.seq, m.sender_role, m.sender_id, m.recipient_role, m.kind, m.round_ordinal,
       m.body, m.artifact_ref, m.needs_reply, m.operation_id, m.created_at
FROM worker_messages m
LEFT JOIN worker_round_openings o
  ON o.worker_id = m.worker_id AND o.round = sqlc.narg(round_ordinal) AND o.seq = m.seq
LEFT JOIN worker_message_reads r
  ON r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = sqlc.arg(reader_session_id)
LEFT JOIN worker_message_blocks b
  ON b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = sqlc.arg(reader_session_id)
WHERE m.worker_id = sqlc.arg(worker_id)
  AND m.recipient_role = sqlc.arg(recipient_role)
  AND (sqlc.narg(kind) IS NULL OR m.kind = sqlc.narg(kind))
  AND m.seq > sqlc.arg(after_seq)
  AND (sqlc.narg(max_seq) IS NULL OR m.seq <= sqlc.narg(max_seq))
  AND (CAST(sqlc.arg(exclude_openings) AS INTEGER) = 0 OR o.seq IS NULL)
  AND r.seq IS NULL
  AND b.seq IS NULL
ORDER BY m.seq LIMIT sqlc.arg(page_limit);

-- name: InsertWorkerMessageRead :execrows
INSERT OR IGNORE INTO worker_message_reads (
    worker_id, seq, reader_session_id, read_at, source, ref
) VALUES (
    sqlc.arg(worker_id), sqlc.arg(seq), sqlc.arg(reader_session_id),
    sqlc.arg(read_at), sqlc.arg(source), sqlc.arg(ref)
);

-- name: ListWorkerMessageReadsByReader :many
SELECT worker_id, seq, reader_session_id, read_at, source, ref
FROM worker_message_reads
WHERE worker_id = sqlc.arg(worker_id) AND reader_session_id = sqlc.arg(reader_session_id)
ORDER BY seq;

-- name: InsertWorkerMessageBlock :execrows
INSERT OR IGNORE INTO worker_message_blocks (
    worker_id, seq, reader_session_id, reason, at
) VALUES (
    sqlc.arg(worker_id), sqlc.arg(seq), sqlc.arg(reader_session_id),
    sqlc.arg(reason), sqlc.arg(at)
);

-- name: InsertWorkerRoundOpening :exec
INSERT OR IGNORE INTO worker_round_openings (worker_id, round, seq)
VALUES (sqlc.arg(worker_id), sqlc.arg(round), sqlc.arg(seq));

-- name: ListWorkerRoundOpeningMessages :many
SELECT m.id, m.worker_id, m.seq, m.sender_role, m.sender_id, m.recipient_role, m.kind, m.round_ordinal,
       m.body, m.artifact_ref, m.needs_reply, m.operation_id, m.created_at
FROM worker_round_openings o
JOIN worker_messages m ON m.worker_id = o.worker_id AND m.seq = o.seq
WHERE o.worker_id = sqlc.arg(worker_id) AND o.round = sqlc.arg(round)
ORDER BY m.seq;

-- name: GetLatestCompleteWorkerRoundBefore :one
-- The latest earlier round whose worker reported its task complete.
SELECT r.ordinal, r.brief FROM worker_rounds r JOIN worker_results res ON res.worker_job_id = r.job_id
WHERE r.worker_id = sqlc.arg(worker_id) AND r.ordinal < sqlc.arg(before_ordinal)
  AND r.settled_at IS NOT NULL AND res.status = 'complete'
  AND CASE WHEN json_valid(res.result_json) THEN json_extract(res.result_json, '$.completion_report.leg_status') END = 'complete'
ORDER BY r.ordinal DESC LIMIT 1;

-- name: ListCurrentWorkerInstructions :many
-- What a round works on once its brief is done: everything asked since the
-- latest round that an instruction started, which a continued round keeps.
SELECT m.id, m.worker_id, m.seq, m.sender_role, m.sender_id, m.recipient_role, m.kind, m.round_ordinal,
       m.body, m.artifact_ref, m.needs_reply, m.operation_id, m.created_at
FROM worker_messages m
WHERE m.worker_id = sqlc.arg(worker_id) AND m.kind = 'instruction'
  AND EXISTS (SELECT 1 FROM worker_rounds r
              WHERE r.worker_id = m.worker_id AND r.ordinal > sqlc.arg(after_round) AND r.ordinal <= sqlc.arg(round)
                AND r.ordinal >= COALESCE((SELECT MAX(s.ordinal) FROM worker_rounds s
                                           WHERE s.worker_id = m.worker_id AND s.started_by = 'instruction'
                                             AND s.ordinal <= sqlc.arg(round)), 0)
                AND ((m.round_ordinal = r.ordinal AND r.ordinal < sqlc.arg(round))
                  OR EXISTS (SELECT 1 FROM worker_round_openings o
                             WHERE o.worker_id = m.worker_id AND o.seq = m.seq AND o.round = r.ordinal)))
ORDER BY m.seq;

-- name: HasUnreadRoundInstruction :one
-- Whether the round a job runs holds an instruction that came after its prompt and that no request to
-- its worker has carried.
SELECT CAST(EXISTS (
    SELECT 1
    FROM worker_rounds r
    JOIN workers w ON w.id = r.worker_id
    JOIN worker_messages m ON m.worker_id = r.worker_id AND m.kind = 'instruction'
    WHERE r.job_id = sqlc.arg(job_id) AND r.settled_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM worker_round_openings o
                      WHERE o.worker_id = r.worker_id AND o.round = r.ordinal AND o.seq = m.seq)
      AND NOT EXISTS (SELECT 1 FROM worker_message_reads d
                      WHERE d.worker_id = r.worker_id AND d.seq = m.seq AND d.reader_session_id = w.child_session_id)
      AND NOT EXISTS (SELECT 1 FROM worker_message_blocks b
                      WHERE b.worker_id = r.worker_id AND b.seq = m.seq AND b.reader_session_id = w.child_session_id)
) AS INTEGER) AS unread;

-- name: UpdateWorkerProfile :execrows
UPDATE workers SET agent_type = sqlc.arg(agent_type), scope_mode = sqlc.arg(scope_mode), charter_json = sqlc.arg(charter_json),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND closed_at IS NULL;

-- name: UpdateWorkerChildSessionAgent :execrows
UPDATE sessions SET agent_type = sqlc.arg(agent_type), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id) AND parent_session_id = sqlc.arg(parent_session_id);

-- name: ListWorkerMessagesBefore :many
SELECT id, worker_id, seq, sender_role, sender_id, recipient_role, kind, round_ordinal,
       body, artifact_ref, needs_reply, operation_id, created_at
FROM worker_messages
WHERE worker_id = sqlc.arg(worker_id) AND seq < sqlc.arg(before_seq)
ORDER BY seq DESC LIMIT sqlc.arg(page_limit);

-- name: GetWorkerResultDisposition :one
SELECT d.result_id, d.worker_id, d.accounted_operation_id, d.accounted_at, d.change_state,
       d.change_operation_id, d.landed_change_id, d.shelve_reason, d.changed_at, d.criteria_outcomes_json,
       CAST(COALESCE(l.undone_at, '') AS TEXT) AS undone_at
FROM worker_result_dispositions d LEFT JOIN landed_changes l ON l.id = d.landed_change_id
WHERE d.result_id = ?;

-- name: ListWorkerResultDispositions :many
SELECT d.result_id, d.worker_id, d.accounted_operation_id, d.accounted_at, d.change_state,
       d.change_operation_id, d.landed_change_id, d.shelve_reason, d.changed_at, d.criteria_outcomes_json,
       CAST(COALESCE(l.undone_at, '') AS TEXT) AS undone_at
FROM worker_result_dispositions d LEFT JOIN landed_changes l ON l.id = d.landed_change_id
WHERE d.worker_id = ? ORDER BY d.result_id;

-- name: RecordWorkerResultCriteriaOutcomes :execrows
INSERT INTO worker_result_dispositions (result_id, worker_id, criteria_outcomes_json)
SELECT res.id, r.worker_id, sqlc.arg(criteria_outcomes_json)
FROM worker_results res JOIN worker_rounds r ON r.job_id = res.worker_job_id
WHERE res.id = sqlc.arg(result_id)
ON CONFLICT (result_id) DO UPDATE SET
    criteria_outcomes_json = excluded.criteria_outcomes_json
WHERE worker_result_dispositions.criteria_outcomes_json = '[]';

-- name: AccountWorkerResult :execrows
INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_operation_id, accounted_at)
VALUES (sqlc.arg(result_id), sqlc.arg(worker_id), sqlc.arg(operation_id), sqlc.arg(accounted_at))
ON CONFLICT (result_id) DO UPDATE SET
    accounted_operation_id = excluded.accounted_operation_id, accounted_at = excluded.accounted_at
WHERE worker_result_dispositions.accounted_at IS NULL;

-- name: SetWorkerResultChangeState :execrows
INSERT INTO worker_result_dispositions (
    result_id, worker_id, change_state, change_operation_id, landed_change_id, shelve_reason, changed_at
) VALUES (
    sqlc.arg(result_id), sqlc.arg(worker_id), sqlc.arg(change_state), sqlc.arg(operation_id),
    sqlc.arg(landed_change_id), sqlc.arg(shelve_reason), sqlc.arg(changed_at)
)
ON CONFLICT (result_id) DO UPDATE SET
    change_state = excluded.change_state, change_operation_id = excluded.change_operation_id,
    landed_change_id = excluded.landed_change_id, shelve_reason = excluded.shelve_reason,
    changed_at = excluded.changed_at
WHERE worker_result_dispositions.change_state IN (
    -- codegen:ChangeState.unsettled:start
    '', 'shelved'
    -- codegen:ChangeState.unsettled:end
);

-- name: GetWorkerResultOwner :one
SELECT r.worker_id, res.worker_job_id
FROM worker_results res JOIN worker_rounds r ON r.job_id = res.worker_job_id
WHERE res.id = ?;

-- name: InsertWorkerWorkspacePreparation :exec
INSERT INTO worker_workspace_preparations (
    worker_id, generation, source_result_id, base_result_id, preparation_ref,
    binding_generation, operation_id, created_at, start_left_out, lost_round_job_id, lost_lane_ref
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetLatestWorkerWorkspacePreparation :one
SELECT worker_id, generation, source_result_id, base_result_id, preparation_ref,
       binding_generation, operation_id, created_at, start_left_out, lost_round_job_id, lost_lane_ref
FROM worker_workspace_preparations WHERE worker_id = ? ORDER BY generation DESC LIMIT 1;

-- name: InsertWorkerDependency :exec
INSERT INTO worker_dependencies (worker_id, dependency_key, producer_worker_id, base_result_id, operation_id, created_at)
VALUES (
    sqlc.arg(worker_id), COALESCE(sqlc.narg(producer_worker_id), 'base'), sqlc.narg(producer_worker_id),
    sqlc.narg(base_result_id), sqlc.arg(operation_id), sqlc.arg(created_at)
);

-- name: ListWorkerDependencies :many
SELECT worker_id, producer_worker_id, base_result_id, operation_id, created_at
FROM worker_dependencies WHERE worker_id = ? ORDER BY created_at, dependency_key;

-- name: ListWorkerProducerIDs :many
SELECT producer_worker_id FROM worker_dependencies
WHERE worker_id = ? AND producer_worker_id IS NOT NULL ORDER BY producer_worker_id;

-- name: DeleteRoundlessWorkerProducerDependencies :exec
DELETE FROM worker_dependencies
WHERE worker_id = sqlc.arg(worker_id)
  AND producer_worker_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM worker_rounds WHERE worker_rounds.worker_id = worker_dependencies.worker_id);

-- name: DeletePlannedRunWorkerProducerDependencies :exec
DELETE FROM worker_dependencies
WHERE producer_worker_id IS NOT NULL
  AND worker_id IN (SELECT id FROM workers WHERE workflow_run_id = sqlc.arg(workflow_run_id) AND closed_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM worker_rounds WHERE worker_rounds.worker_id = worker_dependencies.worker_id);

-- name: GetWorkerOperation :one
SELECT operation_id, session_id, kind, request_digest, receipt_json, created_at
FROM worker_operations WHERE operation_id = ?;

-- name: InsertWorkerOperation :exec
INSERT INTO worker_operations (operation_id, session_id, kind, request_digest, receipt_json, created_at)
VALUES (?, ?, ?, ?, ?, ?);

-- name: GetWorkerSessionBinding :one
SELECT project_id, COALESCE(parent_session_id, '') AS parent_session_id FROM sessions WHERE id = ?;

-- name: GetWorkflowRunSessionID :one
SELECT session_id FROM workflow_runs WHERE id = ?;

-- name: GetLandedChangeJobID :one
SELECT worker_job_id FROM landed_changes WHERE id = ?;

-- name: GetWorkerByChildSession :one
SELECT id, project_id, session_id, name, agent_type, scope_mode, charter_json, child_session_id,
       delegation_id, leg_id, workflow_run_id, workflow_phase, workflow_work_id,
       blueprint_path, blueprint_revision, base_sha, files_json, criteria_json,
       closed_at, closed_reason, next_round_ordinal, next_message_seq,
       operation_id, created_at, updated_at, results_ahead, text_copied
FROM workers WHERE child_session_id = ?;

-- name: ListSessionWriteResults :many
-- The jobs of one chat that hold changes or may, with the checkpoint each
-- settled round holds.
SELECT j.id, CAST(COALESCE(j.merge_status, '') AS TEXT) AS merge_status,
       CAST(COALESCE(j.workspace_relpath, '') AS TEXT) AS workspace_relpath,
       CAST(COALESCE(j.workspace_overlay_id, '') AS TEXT) AS workspace_overlay_id,
       CAST(COALESCE(r.worker_id, '') AS TEXT) AS worker_id,
       CAST(COALESCE(r.checkpoint_id, '') AS TEXT) AS checkpoint_id,
       CAST(r.settled_at IS NOT NULL AS INTEGER) AS round_settled
FROM worker_jobs j
LEFT JOIN worker_rounds r ON r.job_id = j.id
WHERE COALESCE(j.parent_session_id, '') = CAST(sqlc.arg(session_id) AS TEXT)
  AND j.project_id = sqlc.arg(project_id)
  AND (COALESCE(j.merge_status, '') != '' OR json_extract(NULLIF(j.scope_json, ''), '$.mode') = 'write')
ORDER BY j.created_at, j.id;

-- name: CountWorkerLaterUnsettledRounds :one
SELECT COUNT(*) FROM worker_rounds r
JOIN worker_rounds later ON later.worker_id = r.worker_id AND later.ordinal > r.ordinal
WHERE r.job_id = ? AND later.settled_at IS NULL;

-- name: DisposeWorkerResultsByJob :execrows
-- Records how a landing or rejection resolved a worker round's changes, in
-- the transaction that resolved them. Landed and rejected are final; a
-- rejection may also account for the result it concerns.
INSERT INTO worker_result_dispositions (
    result_id, worker_id, accounted_operation_id, accounted_at,
    change_state, change_operation_id, landed_change_id, changed_at
)
SELECT res.id, r.worker_id,
       CASE WHEN sqlc.narg(accounted_at) IS NOT NULL THEN sqlc.arg(operation_id) ELSE '' END,
       sqlc.narg(accounted_at),
       sqlc.arg(change_state), sqlc.arg(operation_id), sqlc.narg(landed_change_id), sqlc.arg(changed_at)
FROM worker_results res JOIN worker_rounds r ON r.job_id = res.worker_job_id
WHERE res.worker_job_id = sqlc.arg(job_id)
ON CONFLICT (result_id) DO UPDATE SET
    change_state = excluded.change_state,
    change_operation_id = excluded.change_operation_id,
    landed_change_id = excluded.landed_change_id,
    shelve_reason = '',
    changed_at = excluded.changed_at,
    accounted_operation_id = CASE WHEN worker_result_dispositions.accounted_at IS NULL
        THEN excluded.accounted_operation_id ELSE worker_result_dispositions.accounted_operation_id END,
    accounted_at = COALESCE(worker_result_dispositions.accounted_at, excluded.accounted_at)
WHERE worker_result_dispositions.change_state IN (
    -- codegen:ChangeState.unsettled:start
    '', 'shelved'
    -- codegen:ChangeState.unsettled:end
);

-- name: AccountWorkerResultsByJob :execrows
-- Records that the coordinator accounted for a worker round's result, from
-- a checklist acknowledgement that named its job.
INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_operation_id, accounted_at)
SELECT res.id, r.worker_id, sqlc.arg(operation_id), sqlc.arg(accounted_at)
FROM worker_results res JOIN worker_rounds r ON r.job_id = res.worker_job_id
WHERE res.worker_job_id = sqlc.arg(job_id)
ON CONFLICT (result_id) DO UPDATE SET
    accounted_operation_id = excluded.accounted_operation_id,
    accounted_at = excluded.accounted_at
WHERE worker_result_dispositions.accounted_at IS NULL;

-- name: BindWorkerChildByJob :execrows
-- A worker's first round spawns its child session; the worker keeps that
-- session for every later round.
UPDATE workers SET child_session_id = sqlc.arg(child_session_id), updated_at = sqlc.arg(updated_at)
WHERE id = (SELECT worker_id FROM worker_rounds WHERE job_id = sqlc.arg(job_id))
  AND child_session_id IS NULL;

-- name: GetWorkerNameByJob :one
SELECT w.name FROM worker_rounds r JOIN workers w ON w.id = r.worker_id WHERE r.job_id = ?;

-- name: ListReferencedWorkerBranches :many
-- Read job bindings and lanes in one snapshot. Before publication the job's own ID names its tree.
WITH terminal AS (SELECT CAST(sqlc.arg(terminal_statuses) AS TEXT) AS statuses)
SELECT p.preparation_ref AS folder, p.worker_id AS lane_worker, p.generation,
       CAST(w.closed_at IS NOT NULL OR p.generation < (
           SELECT MAX(q.generation) FROM worker_workspace_preparations q WHERE q.worker_id = p.worker_id
       ) AS INTEGER) AS retired
FROM worker_workspace_preparations p
JOIN workers w ON w.id = p.worker_id
WHERE p.preparation_ref != ''
UNION ALL
SELECT COALESCE(NULLIF(workspace_relpath, ''), id), '', 0, 0
FROM worker_jobs, terminal
WHERE COALESCE(workspace_relpath, '') != ''
   OR status NOT IN (SELECT value FROM json_each(terminal.statuses));

-- name: ListExistingWorkerJobIDs :many
WITH requested AS (SELECT CAST(sqlc.arg(ids_json) AS TEXT) AS ids_json)
SELECT worker_jobs.id FROM worker_jobs CROSS JOIN requested
WHERE worker_jobs.id IN (SELECT value FROM json_each(requested.ids_json));

-- name: ReleaseWorkerPreparationFolder :execrows
UPDATE worker_workspace_preparations SET preparation_ref = ''
WHERE worker_id = ? AND generation = ? AND preparation_ref = ?;

-- name: GetWorkerJobNames :one
-- A job's worker name and, once its round settles, the result handle, what
-- became of the result's changes, and when the result was accounted for.
SELECT w.name,
       CAST(CASE WHEN r.settled_at IS NOT NULL THEN COALESCE(res.id, '') ELSE '' END AS TEXT) AS result_id,
       CAST(COALESCE(d.change_state, '') AS TEXT) AS change_state,
       CAST(COALESCE(l.undone_at, '') AS TEXT) AS undone_at,
       CAST(COALESCE(d.accounted_at, '') AS TEXT) AS accounted_at
FROM worker_rounds r
JOIN workers w ON w.id = r.worker_id
LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
LEFT JOIN landed_changes l ON l.id = d.landed_change_id
WHERE r.job_id = ?;

-- name: ListWorkerRoundsBefore :many
SELECT r.changed, r.file_result,
       r.worker_id, r.ordinal, r.job_id, r.instruction_first_seq, r.instruction_last_seq,
       r.execution_target, r.review_subject_json, r.operation_id, r.created_at, r.settled_at, r.checkpoint_id, r.start_checkpoint_id, r.legacy_folder_holders, r.brief,
       r.started_by, r.next_round, r.next_refused, r.next_refused_detail,
       COALESCE(r.result_id, '') AS result_id
FROM worker_round_changes r
WHERE r.worker_id = sqlc.arg(worker_id) AND r.ordinal < sqlc.arg(before_ordinal)
ORDER BY r.ordinal DESC LIMIT sqlc.arg(page_limit);

-- name: GetLatestSettledWorkerResultRound :one
SELECT r.changed, r.file_result,
       r.worker_id, r.ordinal, r.job_id, r.instruction_first_seq, r.instruction_last_seq,
       r.execution_target, r.review_subject_json, r.operation_id, r.created_at, r.settled_at, r.checkpoint_id, r.start_checkpoint_id, r.legacy_folder_holders, r.brief,
       r.started_by, r.next_round, r.next_refused, r.next_refused_detail,
       CAST(COALESCE(r.result_id, '') AS TEXT) AS result_id,
       CAST(COALESCE(r.change_state, '') AS TEXT) AS change_state,
       CAST(COALESCE(r.undone_at, '') AS TEXT) AS undone_at,
       CAST(COALESCE(r.accounted_at, '') AS TEXT) AS accounted_at
FROM worker_round_changes r
WHERE r.worker_id = sqlc.arg(worker_id) AND r.settled_at IS NOT NULL AND r.result_id IS NOT NULL
ORDER BY r.ordinal DESC LIMIT 1;

-- name: GetLatestSettledChangedWorkerRoundBefore :one
SELECT r.changed, r.file_result,
       r.ordinal, r.job_id, r.checkpoint_id, r.legacy_folder_holders,
       CAST(COALESCE(r.result_id, '') AS TEXT) AS result_id,
       CAST(COALESCE(r.settled_at, '') AS TEXT) AS settled_at,
       CAST(COALESCE(r.change_state, '') AS TEXT) AS change_state,
       CAST(COALESCE(r.undone_at, '') AS TEXT) AS undone_at
FROM worker_round_changes r
WHERE r.worker_id = sqlc.arg(worker_id) AND r.ordinal < sqlc.arg(before_ordinal)
  AND r.file_result
ORDER BY r.ordinal DESC LIMIT 1;

-- name: GetWorkerStartBase :one
-- The job whose result a worker was asked to start on.
SELECT CAST(json_extract(NULLIF(j.scope_json, ''), '$.base_overlay_id') AS TEXT) AS job_id
FROM worker_rounds r
JOIN worker_jobs j ON j.id = r.job_id
WHERE r.worker_id = sqlc.arg(worker_id)
  AND COALESCE(json_extract(NULLIF(j.scope_json, ''), '$.base_overlay_id'), '') != ''
ORDER BY r.ordinal LIMIT 1;

-- name: ListRecentSettledWorkerResultIDsBefore :many
SELECT res.id
FROM worker_rounds r JOIN worker_results res ON res.worker_job_id = r.job_id
WHERE r.worker_id = sqlc.arg(worker_id) AND r.ordinal < sqlc.arg(before_ordinal)
  AND r.settled_at IS NOT NULL
ORDER BY r.ordinal DESC LIMIT sqlc.arg(page_limit);

-- name: GetWorkerStateSummary :one
SELECT CAST(EXISTS (SELECT 1 FROM worker_rounds r WHERE r.worker_id = w.id) AS INTEGER) AS has_rounds,
       CAST(EXISTS (SELECT 1 FROM worker_rounds r WHERE r.worker_id = w.id AND r.review_subject_json != '') AS INTEGER) AS has_reviewer_round,
       CAST(EXISTS (
           SELECT 1 FROM worker_round_changes r
           WHERE r.worker_id = w.id AND r.file_result
             AND COALESCE(r.change_state, '') = ''
       ) AS INTEGER) AS has_open_changes,
       CAST(EXISTS (
           SELECT 1 FROM worker_round_changes r
           WHERE r.worker_id = w.id AND r.file_result
             AND r.change_state = 'shelved'
       ) AS INTEGER) AS has_shelved_changes
FROM workers w
WHERE w.id = ?;

-- name: ListUnaccountedWorkerResultJobs :many
SELECT r.job_id
FROM worker_rounds r
JOIN worker_results res ON res.worker_job_id = r.job_id
LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
WHERE r.worker_id = sqlc.arg(worker_id) AND r.settled_at IS NOT NULL AND d.accounted_at IS NULL
ORDER BY r.ordinal DESC LIMIT sqlc.arg(page_limit);

-- name: GetWorkerRoundProvenanceByJob :one
SELECT w.name, r.ordinal, w.workflow_work_id,
       CAST(COALESCE((
           SELECT MAX(m.seq) FROM worker_messages m
           WHERE m.worker_id = w.id AND m.sender_role = 'worker' AND m.recipient_role = 'coordinator'
       ), 0) AS INTEGER) AS latest_sent_seq
FROM worker_rounds r JOIN workers w ON w.id = r.worker_id
WHERE r.job_id = ?;

-- name: ListPendingCoordinatorMessageWorkers :many
SELECT w.id, w.name, CAST(COALESCE(MIN(m.created_at), '') AS TEXT) AS oldest_unread_at
FROM workers w
JOIN worker_messages m ON m.worker_id = w.id
LEFT JOIN worker_message_reads r
  ON r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = sqlc.arg(reader_session_id)
LEFT JOIN worker_message_blocks b
  ON b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = sqlc.arg(reader_session_id)
WHERE w.session_id = sqlc.arg(session_id)
  AND m.recipient_role = 'coordinator'
  AND r.seq IS NULL
  AND b.seq IS NULL
GROUP BY w.id, w.name, w.created_at
ORDER BY oldest_unread_at, w.created_at, w.id;

-- name: GetWorkerRoundWireByJob :one
SELECT r.file_result,
       w.id AS worker_record_id, w.name AS worker_name, r.ordinal,
       r.next_round, r.next_refused,
       CAST(COALESCE(r.result_id, '') AS TEXT) AS result_id,
       r.checkpoint_id, r.review_subject_json,
       CAST(COALESCE(r.settled_at, '') AS TEXT) AS settled_at,
       CAST(COALESCE(r.accounted_at, '') AS TEXT) AS accounted_at,
       CAST(COALESCE(r.change_state, '') AS TEXT) AS change_state,
       CAST(COALESCE(r.undone_at, '') AS TEXT) AS undone_at,
       CAST(COALESCE(r.shelve_reason, '') AS TEXT) AS shelve_reason
FROM worker_round_changes r
JOIN workers w ON w.id = r.worker_id
WHERE r.job_id = ?;

-- name: GetArmedWorkerWaitLease :one
SELECT reason, CAST(COALESCE(deadline_at, '') AS TEXT) AS deadline_at
FROM wait_leases
WHERE worker_job_id = sqlc.arg(worker_job_id) AND status = 'armed'
ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: CountUnreadWorkerNotes :one
SELECT COUNT(*)
FROM worker_messages m
LEFT JOIN worker_message_reads r
  ON r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = sqlc.arg(reader_session_id)
LEFT JOIN worker_message_blocks b
  ON b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = sqlc.arg(reader_session_id)
WHERE m.worker_id = sqlc.arg(worker_id) AND m.recipient_role = 'worker' AND m.kind = 'note'
  AND r.seq IS NULL AND b.seq IS NULL
  AND m.seq <= COALESCE((SELECT MAX(s.message_seq) FROM worker_rounds u JOIN worker_stops s ON s.worker_job_id = u.job_id
                         WHERE u.worker_id = m.worker_id AND u.settled_at IS NULL), m.seq);

-- name: CountUnreadCoordinatorWorkerMessages :one
SELECT COUNT(*)
FROM worker_messages m
LEFT JOIN worker_message_reads r
  ON r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = sqlc.arg(reader_session_id)
LEFT JOIN worker_message_blocks b
  ON b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = sqlc.arg(reader_session_id)
WHERE m.worker_id = sqlc.arg(worker_id)
  AND m.recipient_role = 'coordinator'
  AND r.seq IS NULL
  AND b.seq IS NULL;

-- name: InsertWorkerMessageReply :exec
INSERT INTO worker_message_replies (worker_id, message_seq, reply_to_seq)
VALUES (?, ?, ?);

-- name: ListWorkerMessageRepliesRange :many
SELECT message_seq, reply_to_seq
FROM worker_message_replies
WHERE worker_id = sqlc.arg(worker_id)
  AND message_seq >= sqlc.arg(min_seq)
  AND message_seq <= sqlc.arg(max_seq)
ORDER BY message_seq, reply_to_seq;

-- name: InsertWorkerReplyRequest :exec
INSERT INTO worker_reply_requests (worker_id, seq, state)
VALUES (?, ?, 'waiting');

-- name: AnswerWorkerReplyRequest :execrows
UPDATE worker_reply_requests
SET state = 'answered',
    closed_by = sqlc.arg(closed_by),
    closed_at = sqlc.arg(closed_at),
    answer_seq = sqlc.arg(answer_seq)
WHERE worker_id = sqlc.arg(worker_id)
  AND seq = sqlc.arg(seq)
  AND state = 'waiting';

-- name: EndWorkerReplyRequests :execrows
UPDATE worker_reply_requests
SET state = 'ended',
    closed_by = sqlc.arg(closed_by),
    closed_at = sqlc.arg(closed_at)
WHERE worker_id = sqlc.arg(worker_id)
  AND state = 'waiting';

-- name: ListWorkerReplyRequestsRange :many
SELECT worker_id, seq, state, closed_by, closed_at, answer_seq
FROM worker_reply_requests
WHERE worker_id = sqlc.arg(worker_id)
  AND seq >= sqlc.arg(min_seq)
  AND seq <= sqlc.arg(max_seq)
ORDER BY seq;

-- name: CountWaitingCoordinatorReplyRequests :one
SELECT COUNT(*)
FROM worker_reply_requests r
JOIN worker_messages m ON m.worker_id = r.worker_id AND m.seq = r.seq
WHERE r.worker_id = sqlc.arg(worker_id)
  AND r.state = 'waiting'
  AND m.recipient_role = 'coordinator';

-- name: ListWorkerMessageBlocksByReader :many
SELECT worker_id, seq, reader_session_id, reason, at
FROM worker_message_blocks
WHERE worker_id = sqlc.arg(worker_id) AND reader_session_id = sqlc.arg(reader_session_id)
ORDER BY seq;

-- name: ListWorkerLatestRoundOpenings :many
SELECT seq, CAST(MAX(round) AS INTEGER) AS opened_round
FROM worker_round_openings
WHERE worker_id = sqlc.arg(worker_id)
GROUP BY seq
ORDER BY seq;

-- name: GetWorkerMessageHistoryRevision :one
SELECT CAST(
    (SELECT COUNT(*) FROM worker_messages m WHERE m.worker_id = w.id) +
    (SELECT COUNT(*) FROM worker_message_reads r WHERE r.worker_id = w.id) +
    (SELECT COUNT(*) FROM worker_message_blocks b WHERE b.worker_id = w.id) +
    (SELECT COUNT(*) FROM worker_reply_requests q WHERE q.worker_id = w.id AND q.state = 'waiting') +
    2 * (SELECT COUNT(*) FROM worker_reply_requests q WHERE q.worker_id = w.id AND q.state = 'answered') +
    2 * (SELECT COUNT(*) FROM worker_reply_requests q WHERE q.worker_id = w.id AND q.state = 'ended') +
    (SELECT COUNT(*) FROM worker_round_openings o WHERE o.worker_id = w.id)
    AS INTEGER
) AS revision
FROM workers w
WHERE w.id = sqlc.arg(worker_id);

-- name: SetWorkerResultsAhead :execrows
UPDATE workers
SET results_ahead = sqlc.arg(results_ahead),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: InsertWorkerStop :execrows
INSERT INTO worker_stops (worker_job_id, id, requested_by, reason, message_seq, requested_at)
SELECT j.id, sqlc.arg(id), sqlc.arg(requested_by), sqlc.arg(reason), COALESCE((
    SELECT w.next_message_seq - 1 FROM worker_rounds r JOIN workers w ON w.id = r.worker_id WHERE r.job_id = j.id
), 0), sqlc.arg(requested_at)
FROM worker_jobs j
WHERE j.id = sqlc.arg(job_id) AND j.status NOT IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
)
ON CONFLICT (worker_job_id, id) DO NOTHING;

-- name: InsertWorkflowRunStops :exec
-- Records one stop for every job of a run that its transition fenced.
INSERT INTO worker_stops (worker_job_id, id, requested_by, reason, message_seq, requested_at)
SELECT j.id, sqlc.arg(id), 'host', sqlc.arg(reason), COALESCE((
    SELECT w.next_message_seq - 1 FROM worker_rounds r JOIN workers w ON w.id = r.worker_id WHERE r.job_id = j.id
), 0), sqlc.arg(requested_at)
FROM worker_jobs j
WHERE j.workflow_run_id = sqlc.arg(workflow_run_id) AND j.cancel_requested_at IS NOT NULL AND j.status NOT IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
)
ON CONFLICT (worker_job_id, id) DO NOTHING;

-- name: ListWorkerJobStops :many
SELECT worker_job_id, id, requested_by, reason, message_seq, requested_at
FROM worker_stops WHERE worker_job_id = ? ORDER BY message_seq, requested_at, id;

-- name: GetRequestedWorkerStop :one
-- A running round closes out for its coordinator's stop. Any other stop fences it.
SELECT s.reason FROM worker_stops s
JOIN worker_jobs j ON j.id = s.worker_job_id
WHERE j.child_session_id = sqlc.arg(child_session_id) AND j.status = 'running' AND s.requested_by = 'coordinator'
ORDER BY s.message_seq DESC, s.requested_at DESC, s.id DESC LIMIT 1;

-- name: SetWorkerTextCopied :execrows
UPDATE workers SET text_copied = 1, updated_at = sqlc.arg(updated_at) WHERE id = sqlc.arg(id);

-- name: WorkerTextCopied :one
SELECT w.text_copied FROM worker_rounds r JOIN workers w ON w.id = r.worker_id
WHERE r.job_id = sqlc.arg(job_id);

-- name: CountWorkerUnhandledResults :one
-- Results the worker itself delivered that are neither accounted for nor
-- landed, rejected, or shelved. Counts worker_results rows whose provenance
-- is complete_leg (excluding host-written results for failed, canceled, or
-- host-ended rounds) rather than disposition rows so untouched results are
-- included.
SELECT COUNT(*)
FROM worker_rounds r
JOIN worker_results res ON res.worker_job_id = r.job_id
LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
WHERE r.worker_id = sqlc.arg(worker_id)
  AND res.status = 'complete'
  AND json_extract(NULLIF(res.result_json, ''), '$.provenance') = 'complete_leg'
  AND (d.result_id IS NULL OR (d.accounted_at IS NULL AND d.change_state = ''));

-- name: ListWorkerUnhandledResultHandles :many
SELECT res.id
FROM worker_rounds r
JOIN worker_results res ON res.worker_job_id = r.job_id
LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
WHERE r.worker_id = sqlc.arg(worker_id)
  AND res.status = 'complete'
  AND json_extract(NULLIF(res.result_json, ''), '$.provenance') = 'complete_leg'
  AND (d.result_id IS NULL OR (d.accounted_at IS NULL AND d.change_state = ''))
ORDER BY r.ordinal, res.created_at, res.id;

-- name: IsSettlementAdmittedRoundJob :one
SELECT CAST(EXISTS (
    SELECT 1 FROM worker_rounds cur
    JOIN worker_rounds prev ON prev.worker_id = cur.worker_id AND prev.next_round = cur.ordinal
    WHERE cur.job_id = ?
) AS INTEGER);

-- name: ObservedWorkerRoundReach :one
-- The worker's live round, and the last round reached from an observed one by
-- following the rounds each settlement admitted.
WITH RECURSIVE chain(ordinal, next_round) AS (
    SELECT r.ordinal, r.next_round FROM worker_rounds r
    WHERE r.worker_id = sqlc.arg(worker_id) AND r.ordinal = sqlc.arg(observed)
    UNION ALL
    SELECT r.ordinal, r.next_round FROM chain
    JOIN worker_rounds r ON r.worker_id = sqlc.arg(worker_id) AND r.ordinal = chain.next_round
    WHERE r.ordinal > chain.ordinal
)
SELECT CAST(COALESCE((SELECT MAX(live.ordinal) FROM worker_rounds live WHERE live.worker_id = sqlc.arg(worker_id)), 0) AS INTEGER) AS live,
       CAST(COALESCE((SELECT MAX(chain.ordinal) FROM chain), 0) AS INTEGER) AS reached;

-- All intervening losses matter, including generations no round ever used.
-- name: ListWorkerRoundLosses :many
SELECT p.generation, p.lost_lane_ref, p.lost_round_job_id
FROM worker_rounds current_round
JOIN worker_workspace_preparations p ON p.worker_id = current_round.worker_id
WHERE current_round.job_id = sqlc.arg(job_id)
  AND p.lost_lane_ref != '' AND p.generation <= current_round.preparation_generation
  AND p.generation > COALESCE((
      SELECT MAX(earlier.preparation_generation) FROM worker_rounds earlier
      WHERE earlier.worker_id = current_round.worker_id AND earlier.ordinal < current_round.ordinal
  ), 0)
ORDER BY p.generation DESC;

-- name: LatestJobInWorkerPreparation :one
SELECT job_id FROM worker_rounds
WHERE worker_id = ? AND preparation_generation = ?
ORDER BY ordinal DESC LIMIT 1;
