-- Worker job queue.
-- Column lists follow worker_jobs table order so every read shares the
-- generated WorkerJobs row type.
--
-- Empty filter values disable their predicates.

-- name: InsertWorkerJob :exec
INSERT INTO worker_jobs (
    id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
    execution_target, runner_id, claimed_by, claim_token, attempt,
    agent_type, status, spawn_reason,
    prompt, brief, files_json, scope_json, result_json, error, failure_json, created_at, started_at, completed_at,
    overlay_id, tool_loops_used, tool_calls_used, hold_reason, isolated_workspace
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetWorkerJob :one
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs
WHERE id = ?;

-- name: WorkerJobHasParentSession :one
SELECT EXISTS (
    SELECT 1 FROM worker_jobs job
    JOIN sessions parent ON parent.id = job.parent_session_id
    WHERE job.id = sqlc.arg(job_id)
);

-- name: GetWorkerJobBySourceToolCall :one
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs
WHERE parent_session_id = ? AND source_tool_call_id = ?
LIMIT 1;

-- name: GetLatestWorkerJobByChildSession :one
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs
WHERE child_session_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: NextPendingWorkerJob :one
WITH filter AS (SELECT CAST(sqlc.arg(unreadable_ids) AS TEXT) AS jobs)
SELECT id, parent_session_id FROM worker_jobs, filter
WHERE status = 'pending' AND cancel_requested_at IS NULL
  AND id NOT IN (SELECT value FROM json_each(NULLIF(filter.jobs, '')))
  AND COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.retry_not_before_ms'), 0) <= CAST(sqlc.arg(eligible_ms) AS INTEGER)
  AND (COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.retry_not_before_ms'), 0) = 0 OR COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.provider_route'), '') = ''
    OR COALESCE((SELECT MAX(CASE WHEN probe.status = 'running' THEN 9223372036854775807
                                 ELSE json_extract(NULLIF(probe.failure_json, ''), '$.retry_not_before_ms') END)
       FROM worker_jobs probe
       WHERE probe.status IN (
           -- codegen:WorkerStatus.contends:start
           'pending', 'running'
           -- codegen:WorkerStatus.contends:end
       ) AND probe.cancel_requested_at IS NULL
         AND json_extract(NULLIF(probe.failure_json, ''), '$.retry_not_before_ms') > 0
         AND json_extract(NULLIF(probe.failure_json, ''), '$.provider_route') = json_extract(NULLIF(worker_jobs.failure_json, ''), '$.provider_route')
    ), 0) <= CAST(sqlc.arg(eligible_ms) AS INTEGER))
  AND NOT EXISTS (
    SELECT 1 FROM worker_prerequisites dependency
    -- A long-lived producer is ready on its assignment: latest round settled,
    -- complete or open, no open or shelved changes, and its latest result that
    -- changed anything was landed.
    LEFT JOIN worker_rounds origin ON origin.job_id = dependency.prerequisite_id
    LEFT JOIN worker_assignment_state state ON state.worker_id = origin.worker_id
    JOIN worker_jobs upstream ON upstream.id = COALESCE(NULLIF(state.latest_job_id, ''), dependency.prerequisite_id)
    WHERE dependency.worker_job_id = worker_jobs.id
      AND (upstream.status !=
          -- codegen:WorkerStatus=complete:start
          'complete'
          -- codegen:WorkerStatus=complete:end
        OR COALESCE(json_extract(upstream.result_json, '$.status'), '') NOT IN (
          -- codegen:WorkerSummaryStatus.satisfies_dependents:start
          'complete', 'open'
          -- codegen:WorkerSummaryStatus.satisfies_dependents:end
          )
        OR (json_extract(upstream.scope_json, '$.mode') =
          -- codegen:TaskScopeMode=write:start
          'write'
          -- codegen:TaskScopeMode=write:end
          AND COALESCE(upstream.merge_status, '') NOT IN (
          -- codegen:WorkerMergeStatus.available:start
          'merged', 'aborted'
          -- codegen:WorkerMergeStatus.available:end
          ))
        OR COALESCE(state.latest_round_unsettled, 0) != 0
        OR COALESCE(state.has_unlanded_changes, 0) != 0
        OR COALESCE(state.latest_changed_state, '') NOT IN ('',
          -- codegen:ChangeState=landed:start
          'landed'
          -- codegen:ChangeState=landed:end
          ))
  )
  AND NOT EXISTS (
    SELECT 1 FROM worker_rounds cur
    JOIN worker_rounds prev ON prev.worker_id = cur.worker_id AND prev.ordinal < cur.ordinal
    JOIN worker_jobs prev_job ON prev_job.id = prev.job_id
    WHERE cur.job_id = worker_jobs.id
      AND EXISTS (
        SELECT 1 FROM worker_current_outcomes o
        WHERE o.worker_job_id = prev_job.id
          AND o.outcome_kind = 'result'
          AND o.delivered_at IS NULL
      )
  )
  AND worker_jobs.execution_target = sqlc.arg(execution_target)
  AND (sqlc.arg(project_id) = '' OR worker_jobs.project_id = sqlc.arg(project_id))
ORDER BY worker_jobs.created_at, worker_jobs.id LIMIT 1;

-- Admission holds the session gate before the claim transaction starts.
-- name: ClaimWorkerJob :one
UPDATE worker_jobs
SET status = 'running', started_at = COALESCE(started_at, sqlc.arg(started_at)), claimed_by = sqlc.arg(claimed_by),
    claim_token = sqlc.arg(claim_token), attempt = attempt + 1,
    heartbeat_at = sqlc.arg(heartbeat_at), lease_expires_at = sqlc.arg(lease_expires_at)
WHERE worker_jobs.id = sqlc.arg(id) AND status = 'pending' AND cancel_requested_at IS NULL
  AND COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.retry_not_before_ms'), 0) <= CAST(sqlc.arg(eligible_ms) AS INTEGER)
  AND (COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.retry_not_before_ms'), 0) = 0 OR COALESCE(json_extract(NULLIF(worker_jobs.failure_json, ''), '$.provider_route'), '') = ''
    OR COALESCE((SELECT MAX(CASE WHEN probe.status = 'running' THEN 9223372036854775807
                                 ELSE json_extract(NULLIF(probe.failure_json, ''), '$.retry_not_before_ms') END)
       FROM worker_jobs probe
       WHERE probe.status IN (
           -- codegen:WorkerStatus.contends:start
           'pending', 'running'
           -- codegen:WorkerStatus.contends:end
       ) AND probe.cancel_requested_at IS NULL
         AND json_extract(NULLIF(probe.failure_json, ''), '$.retry_not_before_ms') > 0
         AND json_extract(NULLIF(probe.failure_json, ''), '$.provider_route') = json_extract(NULLIF(worker_jobs.failure_json, ''), '$.provider_route')
    ), 0) <= CAST(sqlc.arg(eligible_ms) AS INTEGER))
  AND NOT EXISTS (
    SELECT 1 FROM worker_prerequisites dependency
    -- A long-lived producer is ready on its assignment: latest round settled,
    -- complete or open, no open or shelved changes, and its latest result that
    -- changed anything was landed.
    LEFT JOIN worker_rounds origin ON origin.job_id = dependency.prerequisite_id
    LEFT JOIN worker_assignment_state state ON state.worker_id = origin.worker_id
    JOIN worker_jobs upstream ON upstream.id = COALESCE(NULLIF(state.latest_job_id, ''), dependency.prerequisite_id)
    WHERE dependency.worker_job_id = worker_jobs.id
      AND (upstream.status !=
          -- codegen:WorkerStatus=complete:start
          'complete'
          -- codegen:WorkerStatus=complete:end
        OR COALESCE(json_extract(upstream.result_json, '$.status'), '') NOT IN (
          -- codegen:WorkerSummaryStatus.satisfies_dependents:start
          'complete', 'open'
          -- codegen:WorkerSummaryStatus.satisfies_dependents:end
          )
        OR (json_extract(upstream.scope_json, '$.mode') =
          -- codegen:TaskScopeMode=write:start
          'write'
          -- codegen:TaskScopeMode=write:end
          AND COALESCE(upstream.merge_status, '') NOT IN (
          -- codegen:WorkerMergeStatus.available:start
          'merged', 'aborted'
          -- codegen:WorkerMergeStatus.available:end
          ))
        OR COALESCE(state.latest_round_unsettled, 0) != 0
        OR COALESCE(state.has_unlanded_changes, 0) != 0
        OR COALESCE(state.latest_changed_state, '') NOT IN ('',
          -- codegen:ChangeState=landed:start
          'landed'
          -- codegen:ChangeState=landed:end
          ))
  )
  AND NOT EXISTS (
    SELECT 1 FROM worker_rounds cur
    JOIN worker_rounds prev ON prev.worker_id = cur.worker_id AND prev.ordinal < cur.ordinal
    JOIN worker_jobs prev_job ON prev_job.id = prev.job_id
    WHERE cur.job_id = worker_jobs.id
      AND EXISTS (
        SELECT 1 FROM worker_current_outcomes o
        WHERE o.worker_job_id = prev_job.id
          AND o.outcome_kind = 'result'
          AND o.delivered_at IS NULL
      )
  )
  AND (CAST(sqlc.arg(max_running) AS INTEGER) <= 0 OR
       (SELECT COUNT(*) FROM worker_jobs active
        WHERE active.status = 'running' AND active.execution_target = worker_jobs.execution_target) < sqlc.arg(max_running))
RETURNING worker_jobs.id;

-- Cancellation intent fences execution outcomes before runtime interruption.
-- name: RequestWorkerCancellation :execrows
UPDATE worker_jobs SET cancel_requested_at = COALESCE(cancel_requested_at, sqlc.arg(requested_at))
WHERE id = sqlc.arg(id) AND status NOT IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
);

-- name: FenceIdleWorkerJob :execrows
-- A stopped job that no executor holds has no turn left to close out.
UPDATE worker_jobs SET cancel_requested_at = COALESCE(cancel_requested_at, sqlc.arg(requested_at))
WHERE id = sqlc.arg(id) AND status IN (
    -- codegen:WorkerStatus.unleased:start
    'pending', 'waiting', 'held'
    -- codegen:WorkerStatus.unleased:end
);

-- name: ListInterruptedWorkerCancellationIDs :many
-- Jobs whose stop nobody is carrying out.
SELECT id FROM worker_jobs
WHERE (cancel_requested_at IS NOT NULL OR EXISTS (SELECT 1 FROM worker_stops s WHERE s.worker_job_id = worker_jobs.id))
  AND (status IN (
      -- codegen:WorkerStatus.unleased:start
      'pending', 'waiting', 'held'
      -- codegen:WorkerStatus.unleased:end
  ) OR
       (status = 'running' AND (lease_expires_at IS NULL OR lease_expires_at < sqlc.arg(expired_before))))
ORDER BY created_at, id LIMIT 256;

-- name: InsertWorkerAttempt :exec
INSERT INTO worker_attempts (
    id, worker_job_id, attempt, claim_token, claimed_by, status, started_at
)
SELECT sqlc.arg(id), worker_jobs.id, worker_jobs.attempt, sqlc.arg(claim_token),
       COALESCE(worker_jobs.claimed_by, ''), 'running', sqlc.arg(started_at)
FROM worker_jobs
WHERE worker_jobs.id = sqlc.arg(worker_job_id)
  AND worker_jobs.status = 'running'
  AND worker_jobs.claim_token = sqlc.arg(claim_token);

-- name: CompleteWorkerAttempt :execrows
UPDATE worker_attempts
SET status = sqlc.arg(status), error = sqlc.arg(error),
    failure_json = sqlc.arg(failure_json), completed_at = sqlc.arg(completed_at)
WHERE worker_job_id = sqlc.arg(worker_job_id)
  AND claim_token = sqlc.arg(claim_token)
  AND status = 'running';

-- name: CountWorkerAttemptsAfter :one
SELECT COUNT(*) FROM worker_attempts
WHERE worker_job_id = sqlc.arg(worker_job_id) AND status != 'suspended' AND started_at > sqlc.arg(after);

-- name: InsertWorkerResult :exec
INSERT INTO worker_results (
    id, worker_job_id, worker_attempt_id, status, result_json,
    error, failure_json, created_at
)
SELECT sqlc.arg(id), sqlc.arg(worker_job_id), worker_attempts.id,
       sqlc.arg(status), sqlc.arg(result_json), sqlc.arg(error),
       sqlc.arg(failure_json), sqlc.arg(created_at)
FROM worker_attempts
WHERE worker_attempts.worker_job_id = sqlc.arg(worker_job_id)
  AND worker_attempts.claim_token = sqlc.arg(claim_token)
ON CONFLICT(worker_job_id) DO NOTHING;

-- The assignment and its attempt own settlement. Round cards are optional
-- projections and may not exist when delivery is lost. A later round neither
-- changes nor contains this one; only a rejection withdraws it.
-- name: GetWorkerAttemptResultID :one
SELECT worker_results.id
FROM worker_results
JOIN worker_attempts ON worker_attempts.id = worker_results.worker_attempt_id
  AND worker_attempts.worker_job_id = worker_results.worker_job_id
LEFT JOIN worker_result_dispositions ON worker_result_dispositions.result_id = worker_results.id
WHERE worker_results.worker_job_id = sqlc.arg(worker_job_id)
  AND worker_results.status = sqlc.arg(result_status)
  AND worker_attempts.attempt = sqlc.arg(attempt)
  AND worker_attempts.status = sqlc.arg(attempt_status)
  AND COALESCE(worker_result_dispositions.change_state, '') <> CAST(sqlc.arg(rejected_state) AS TEXT);

-- Terminal transitions use status and claim predicates.

-- name: CompleteWorkerJob :execrows
UPDATE worker_jobs
SET status = 'complete', result_json = sqlc.arg(result_json), error = NULL, failure_json = NULL,
    completed_at = COALESCE(completed_at, sqlc.arg(completed_at)),
    claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running'
  AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL;

-- Decision requests suspend the worker. A stopped worker is not left asking.
-- name: SuspendWorkerJobForDecision :execrows
UPDATE worker_jobs
SET status = 'held', hold_reason = 'decision', result_json = sqlc.arg(result_json), error = NULL, failure_json = NULL,
    completed_at = COALESCE(completed_at, sqlc.arg(completed_at)),
    claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running'
  AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_stops s WHERE s.worker_job_id = worker_jobs.id);

-- A failed write round with changes keeps them pending on its branch.
-- A stopped round ends as canceled, however its turn ended.
-- name: FailWorkerJob :execrows
UPDATE worker_jobs
SET status = 'failed', result_json = sqlc.narg(partial_result), error = sqlc.arg(error), failure_json = sqlc.arg(failure_json),
    completed_at = COALESCE(completed_at, sqlc.arg(completed_at)),
    claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL,
    merge_status = CASE WHEN CAST(sqlc.arg(kept_checkpoint) AS TEXT) != '' THEN 'pending' ELSE 'aborted' END,
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running'
  AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_stops s WHERE s.worker_job_id = worker_jobs.id);

-- Retry preserves the child session and workspace. A stopped job is never repeated.
-- name: RetryWorkerJob :execrows
UPDATE worker_jobs
SET status = 'pending', error = sqlc.arg(error), failure_json = sqlc.arg(failure_json),
    claimed_by = NULL, claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running'
  AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_stops s WHERE s.worker_job_id = worker_jobs.id);

-- A stopped write round with changes keeps them pending on its branch.
-- name: CancelWorkerJob :execrows
UPDATE worker_jobs
SET status = 'canceled', hold_reason = '', result_json = sqlc.arg(result_json), error = sqlc.narg(recovery_notice), failure_json = NULL,
    completed_at = COALESCE(completed_at, sqlc.arg(completed_at)),
    claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL,
    merge_status = CASE WHEN CAST(sqlc.arg(kept_checkpoint) AS TEXT) != '' THEN 'pending' ELSE 'aborted' END,
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status NOT IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
);

-- ListLeftHeldWorkerJobs names held jobs whose workflow pause is over.
-- name: ListLeftHeldWorkerJobs :many
SELECT j.id
FROM worker_jobs j
WHERE j.hold_reason = 'pause' AND NOT EXISTS (
    SELECT 1 FROM workflow_runs w WHERE w.id = j.workflow_run_id AND w.holds_workers = 1)
ORDER BY j.created_at, j.id;

-- ResumeWorkerJobDecision requeues a worker with its lifetime state intact.
-- name: ResumeWorkerJobDecision :execrows
UPDATE worker_jobs
SET status = 'pending', hold_reason = '', result_json = NULL, error = NULL, failure_json = NULL,
    started_at = NULL, completed_at = NULL,
    claimed_by = NULL, claim_token = NULL, heartbeat_at = NULL, lease_expires_at = NULL,
    merge_status = NULL,
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND child_session_id = sqlc.arg(child_session_id)
  AND hold_reason = 'decision' AND cancel_requested_at IS NULL;

-- Scope predicates remain indexable when the status filter is empty.

-- name: ListWorkerJobs :many
WITH filter AS (SELECT CAST(sqlc.arg(statuses_json) AS TEXT) AS statuses)
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs, filter
WHERE 1 = 1
  AND (json_array_length(filter.statuses) = 0 OR status IN (SELECT value FROM json_each(filter.statuses)))
ORDER BY created_at, id;

-- name: ListSessionWorkerJobs :many
WITH filter AS (SELECT CAST(sqlc.arg(statuses_json) AS TEXT) AS statuses)
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs, filter
WHERE parent_session_id = sqlc.arg(parent_session_id)
  AND (json_array_length(filter.statuses) = 0 OR status IN (SELECT value FROM json_each(filter.statuses)))
ORDER BY created_at, id;

-- name: ListWorkerJobIDsInSessionFamily :many
WITH RECURSIVE family(id) AS (
    SELECT sessions.id FROM sessions WHERE sessions.id = sqlc.arg(root_session_id)
    UNION
    SELECT s.id FROM sessions s JOIN family f ON s.parent_session_id = f.id
)
SELECT w.id
FROM worker_jobs w
JOIN family f ON f.id = w.parent_session_id
WHERE w.project_id = sqlc.arg(project_id)
ORDER BY w.created_at, w.id;

-- name: ListProjectWorkerJobs :many
WITH filter AS (SELECT CAST(sqlc.arg(statuses_json) AS TEXT) AS statuses)
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs, filter
WHERE project_id = sqlc.arg(project_id)
  AND (json_array_length(filter.statuses) = 0 OR status IN (SELECT value FROM json_each(filter.statuses)))
ORDER BY created_at, id;

-- name: ListWorkflowWorkerJobs :many
WITH filter AS (SELECT CAST(sqlc.arg(statuses_json) AS TEXT) AS statuses)
SELECT id, project_id, workspace_root_id, workspace_path, workspace_key, delegation_id, leg_id, parent_session_id, source_tool_call_id, source_args_digest, child_session_id, workflow_run_id, workflow_phase, workflow_work_id,
       execution_target, runner_id, claimed_by, claim_token, attempt, heartbeat_at, lease_expires_at,
       agent_type, status, spawn_reason, prompt, brief, files_json, scope_json, result_json,
       error, failure_json, created_at, started_at, completed_at, workspace_baseline_id, workspace_overlay_id, workspace_relpath, merge_status,
       overlay_id, max_tool_loops, budget_request_json, tool_loops_used, tool_calls_used,
       cancel_requested_at, merge_claim_token, merge_heartbeat_at, merge_lease_expires_at, hold_reason, isolated_workspace
FROM worker_jobs, filter
WHERE workflow_run_id = sqlc.arg(workflow_run_id)
  AND (json_array_length(filter.statuses) = 0 OR status IN (SELECT value FROM json_each(filter.statuses)))
ORDER BY created_at, id;

-- name: SetWorkerJobChildSession :exec
UPDATE worker_jobs SET child_session_id = ? WHERE id = ?;

-- name: JobHasUnboundChat :one
SELECT EXISTS (
    SELECT 1 FROM worker_jobs j
    JOIN sessions s ON s.id = sqlc.arg(chat_id) AND s.parent_session_id = j.parent_session_id
    WHERE j.id = sqlc.arg(job_id) AND j.child_session_id IS NULL
);

-- SetWorkerJobWorkspace binds one sandbox and its matching baseline.
-- A losing claim returns zero rows.
-- name: SetWorkerJobWorkspace :execrows
UPDATE worker_jobs
SET workspace_relpath = sqlc.arg(workspace_relpath),
    workspace_baseline_id = sqlc.arg(workspace_baseline_id)
WHERE id = sqlc.arg(id) AND (workspace_relpath IS NULL OR TRIM(workspace_relpath) = '');

-- name: ClearWorkerJobWorkspaceRoot :exec
UPDATE worker_jobs SET workspace_relpath = NULL WHERE id = ?;

-- SetWorkerJobMergeStatus is the unconditioned merge-state write; any explicit
-- status set exits a merge-apply claim, so the claim fields clear with it.
-- name: SetWorkerJobMergeStatus :execrows
UPDATE worker_jobs SET merge_status = ?,
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = ?;

-- SetLiveWorkerJobMergeStatus changes pending or rebasing overlays.
-- name: SetLiveWorkerJobMergeStatus :execrows
UPDATE worker_jobs SET merge_status = ?,
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = ? AND merge_status IN (
    -- codegen:WorkerMergeStatus.unclaimed:start
    'pending', 'rebasing'
    -- codegen:WorkerMergeStatus.unclaimed:end
);

-- BeginWorkerJobMergeApply leases a pending branch with a workspace for apply.
-- name: BeginWorkerJobMergeApply :execrows
UPDATE worker_jobs SET merge_status = 'applying',
    merge_claim_token = sqlc.arg(claim_token), merge_heartbeat_at = sqlc.arg(heartbeat_at),
    merge_lease_expires_at = sqlc.arg(lease_expires_at)
WHERE worker_jobs.id = sqlc.arg(id) AND EXISTS (SELECT 1 FROM landable_worker_overlays l WHERE l.id = worker_jobs.id);

-- name: RenewWorkerJobMergeClaim :execrows
UPDATE worker_jobs
SET merge_heartbeat_at = sqlc.arg(heartbeat_at), merge_lease_expires_at = sqlc.arg(lease_expires_at)
WHERE id = sqlc.arg(id) AND merge_status = 'applying' AND merge_claim_token = sqlc.arg(claim_token);

-- ReleaseWorkerJobMergeApply requires the active claim token.
-- name: ReleaseWorkerJobMergeApply :execrows
UPDATE worker_jobs SET merge_status = 'pending',
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND merge_status = 'applying' AND merge_claim_token = sqlc.arg(claim_token);

-- ReclaimExpiredWorkerJobMergeApply takes over an orphaned applying row whose
-- lease lapsed (host crash mid-apply). A live apply keeps its lease renewed and
-- is never reclaimed.
-- name: ReclaimExpiredWorkerJobMergeApply :execrows
UPDATE worker_jobs
SET merge_claim_token = sqlc.arg(claim_token), merge_heartbeat_at = sqlc.arg(heartbeat_at),
    merge_lease_expires_at = sqlc.arg(lease_expires_at)
WHERE id = sqlc.arg(id) AND merge_status = 'applying'
  AND (merge_claim_token IS NULL OR merge_lease_expires_at IS NULL
       OR merge_lease_expires_at < sqlc.arg(expired_before));

-- name: ListMergeApplyingWorkerJobIDs :many
SELECT id FROM worker_jobs WHERE merge_status = 'applying' ORDER BY created_at, id;

-- ListLandableOverlayWorkerJobs names finished write jobs whose overlay can
-- still be landed (including shelved results), for restoring ready cards at startup.
-- name: ListLandableOverlayWorkerJobs :many
SELECT id, parent_session_id FROM landable_worker_overlays
ORDER BY created_at, id;

-- SetWorkerJobProgress stores usage counters at a model-turn boundary.
-- name: SetWorkerJobProgress :exec
UPDATE worker_jobs SET tool_loops_used = ?, tool_calls_used = ? WHERE id = ?;

-- name: CountRunningWorkerJobs :one
SELECT COUNT(*) FROM worker_jobs WHERE status = 'running' AND execution_target = ?;

-- name: RenewWorkerClaim :execrows
UPDATE worker_jobs
SET heartbeat_at = sqlc.arg(heartbeat_at), lease_expires_at = sqlc.arg(lease_expires_at)
WHERE id = sqlc.arg(id) AND status = 'running' AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL;

-- name: ListExpiredWorkerJobIDs :many
SELECT id FROM worker_jobs
WHERE status = 'running' AND lease_expires_at IS NOT NULL
  AND lease_expires_at < sqlc.arg(expired_before)
ORDER BY created_at, id;

-- name: ListPendingWorkerOutcomeIDs :many
SELECT worker_job_id FROM worker_current_outcomes
WHERE delivered_at IS NULL
ORDER BY completed_at, created_at, worker_job_id
LIMIT 256;

-- name: ListPendingWorkerOutcomeIDsByParent :many
SELECT worker_job_id FROM worker_current_outcomes
WHERE project_id = sqlc.arg(project_id)
  AND parent_session_id = sqlc.arg(parent_session_id)
  AND delivered_at IS NULL
ORDER BY completed_at, created_at, worker_job_id;

-- name: GetPendingWorkerOutcome :one
SELECT worker_job_id, outcome_kind, outcome_id
FROM worker_current_outcomes
WHERE worker_job_id = ?
  AND delivered_at IS NULL;

-- name: ListPendingWorkerOverlayIDsByParent :many
SELECT id FROM undecided_worker_overlays
WHERE project_id = sqlc.arg(project_id)
  AND parent_session_id = sqlc.arg(parent_session_id)
ORDER BY created_at, id;

-- name: ListUndecidedWorkerOverlayIDsBySession :many
SELECT id FROM undecided_worker_overlays
WHERE parent_session_id = sqlc.arg(parent_session_id)
ORDER BY created_at, id;

-- name: MarkWorkerResultDelivered :execrows
UPDATE worker_results
SET delivered_at = sqlc.arg(delivered_at)
WHERE worker_results.worker_job_id = sqlc.arg(worker_job_id)
  AND worker_results.id = sqlc.arg(outcome_id)
  AND worker_results.delivered_at IS NULL
  AND EXISTS (
      SELECT 1 FROM worker_current_outcomes
      WHERE outcome_kind = 'result' AND outcome_id = worker_results.id
  );

-- name: MarkWorkerDecisionDelivered :execrows
UPDATE worker_decisions
SET delivered_at = sqlc.arg(delivered_at)
WHERE worker_decisions.job_id = sqlc.arg(worker_job_id)
  AND worker_decisions.id = sqlc.arg(outcome_id)
  AND worker_decisions.delivered_at IS NULL
  AND EXISTS (
      SELECT 1 FROM worker_current_outcomes
      WHERE outcome_kind = 'decision' AND outcome_id = worker_decisions.id
  );

-- name: MarkWorkerCurrentOutcomeDelivered :execrows
UPDATE worker_results
SET delivered_at = sqlc.arg(delivered_at)
WHERE worker_job_id = sqlc.arg(worker_job_id)
  AND delivered_at IS NULL;

-- The ended rounds whose results say that their changes are still in this workspace.
-- name: ListWorkerJobsWithChangesInWorkspace :many
SELECT id FROM worker_jobs
WHERE status IN (
    -- codegen:WorkerStatus.unsuccessful:start
    'failed', 'canceled'
    -- codegen:WorkerStatus.unsuccessful:end
) AND json_extract(NULLIF(result_json, ''), '$.change_report.changes_in_workspace') = CAST(sqlc.arg(workspace) AS TEXT)
ORDER BY created_at, id;

-- name: AmendWorkerJobResult :exec
UPDATE worker_jobs SET result_json = ?
WHERE id = ? AND status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
);

-- name: AmendWorkerResult :exec
UPDATE worker_results SET result_json = ? WHERE worker_job_id = ?;

-- name: InsertCanceledWorkerResult :exec
INSERT INTO worker_results (
    id, worker_job_id, worker_attempt_id, status, result_json, error, failure_json, created_at
)
VALUES (
    sqlc.arg(id), sqlc.arg(worker_job_id),
    (SELECT id FROM worker_attempts
     WHERE worker_job_id = sqlc.arg(worker_job_id)
       AND (sqlc.arg(claim_token) = '' OR claim_token = sqlc.arg(claim_token))
     ORDER BY attempt DESC LIMIT 1),
    'canceled', sqlc.arg(result_json),
    COALESCE((SELECT error FROM worker_jobs WHERE id = sqlc.arg(worker_job_id)), ''), NULL, sqlc.arg(created_at)
)
ON CONFLICT(worker_job_id) DO NOTHING;

-- name: GetLandedChangeIDByWorkerJobID :one
SELECT id FROM landed_changes WHERE worker_job_id = ?;

-- SetWorkerJobMergedFromApplying commits a claimed promotion.
-- name: SetWorkerJobMergedFromApplying :execrows
UPDATE worker_jobs
SET merge_status = 'merged',
    merge_claim_token = NULL, merge_heartbeat_at = NULL, merge_lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND merge_status = 'applying'
  AND merge_claim_token = sqlc.arg(claim_token);

-- A rewind takes back the files of every landing its removed turns promoted.
-- name: UndoLandedChangesFromSessionOrd :exec
UPDATE landed_changes SET undone_at = sqlc.arg(undone_at)
WHERE undone_at IS NULL AND worker_job_id IN (
    SELECT o.job_id
    FROM messages m
    JOIN session_source_turns t ON t.opening_message_id = m.id
    JOIN sessions s ON s.id = t.session_id
    JOIN source_operations o ON o.project_id = s.project_id AND o.session_id = t.session_id AND o.turn = t.turn
    WHERE m.session_id = sqlc.arg(session_id) AND m.ord >= sqlc.arg(ord)
      AND o.cause = 'overlay_promote'
);

-- name: InsertLandedChange :exec
INSERT INTO landed_changes (
    id, worker_job_id, canonical_path, delegation_id, workflow_run_id,
    changed_paths_json, deleted_paths_json, scan_required, scan_id, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- ParkWorkerJob releases a worker claim while a durable wait lease owns its wakeup.
-- A stopped job does not wait.
-- name: ParkWorkerJob :execrows
UPDATE worker_jobs
SET status = 'waiting', claimed_by = NULL, claim_token = NULL,
    heartbeat_at = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg(id) AND status = 'running' AND claim_token = sqlc.arg(claim_token) AND cancel_requested_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM worker_stops s WHERE s.worker_job_id = worker_jobs.id);

-- name: SuspendWorkerAttempt :execrows
UPDATE worker_attempts
SET status = 'suspended', completed_at = sqlc.arg(completed_at)
WHERE worker_job_id = sqlc.arg(worker_job_id)
  AND claim_token = sqlc.arg(claim_token)
  AND status = 'running';

-- name: ExpireWorkerWaitLeases :execrows
UPDATE wait_leases
SET status = 'timed_out', winner_json = '{"kind":"timer"}',
    updated_at = sqlc.arg(updated_at), resolved_at = sqlc.arg(resolved_at)
WHERE status = 'armed' AND worker_job_id IS NOT NULL
  AND deadline_at <= sqlc.arg(expired_before);

-- name: ListParkedWorkerWaits :many
-- The armed waits of jobs that are parked on them. A job still running is not parked yet.
SELECT wl.id, wl.session_id, w.id AS worker_job_id, wl.conditions_json
FROM wait_leases wl
JOIN worker_jobs w ON w.id = wl.worker_job_id
WHERE wl.status = 'armed' AND w.status = 'waiting'
ORDER BY wl.id;

-- name: ListReadyWaitingWorkerJobs :many
SELECT DISTINCT w.id AS worker_job_id, wl.session_id
FROM wait_leases wl
JOIN worker_jobs w ON w.id = wl.worker_job_id
WHERE wl.status IN (
    -- codegen:WaitLeaseStatus.woken:start
    'resolved', 'timed_out'
    -- codegen:WaitLeaseStatus.woken:end
)
  AND wl.resume_delivered_at IS NULL
  AND w.status = 'waiting'
ORDER BY w.id;

-- name: ResumeWaitingWorkerJob :execrows
UPDATE worker_jobs SET status = 'pending'
WHERE id = sqlc.arg(id) AND status = 'waiting' AND cancel_requested_at IS NULL;

-- name: CancelWorkerWaitLeases :execrows
UPDATE wait_leases
SET status = 'canceled', updated_at = sqlc.arg(updated_at),
    resolved_at = sqlc.arg(resolved_at)
WHERE worker_job_id = sqlc.arg(worker_job_id) AND status = 'armed';

-- name: ListLandedPathDeltas :many
SELECT changed_paths_json, deleted_paths_json
FROM landed_changes
WHERE delegation_id = sqlc.arg(delegation_id) AND canonical_path = sqlc.arg(canonical_path)
  AND undone_at IS NULL
ORDER BY rowid;

-- name: ListLandedPathDeltasForSession :many
SELECT lc.changed_paths_json, lc.deleted_paths_json
FROM landed_changes AS lc
JOIN worker_jobs AS wj ON wj.id = lc.worker_job_id
WHERE wj.parent_session_id = sqlc.arg(parent_session_id) AND lc.canonical_path = sqlc.arg(canonical_path)
  AND lc.undone_at IS NULL
ORDER BY lc.rowid;

-- SetWorkerJobOverlay attaches the sealed overlay manifest to a completing
-- claim. It is written once, under the claim that produced the branch.
-- name: SetWorkerJobOverlay :execrows
UPDATE worker_jobs
SET workspace_overlay_id = sqlc.arg(workspace_overlay_id)
WHERE id = sqlc.arg(id) AND claim_token = sqlc.arg(claim_token) AND workspace_overlay_id IS NULL;

-- Jobs own provisioning before their branch path and baseline are published.
-- name: ListWorkerJobsForBranchRetention :many
SELECT id, project_id, status, merge_status, workspace_overlay_id, workspace_relpath
FROM worker_jobs
WHERE workspace_relpath IS NOT NULL AND workspace_relpath != ''
ORDER BY created_at, id;

-- name: ListSessionWorkerPage :many
SELECT * FROM worker_jobs
WHERE project_id = sqlc.arg(project_id)
  AND parent_session_id = sqlc.arg(parent_session_id)
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR status = sqlc.arg(status))
  AND created_at <= CAST(sqlc.arg(before_created_at) AS TEXT)
  AND (created_at > CAST(sqlc.arg(after_created_at) AS TEXT)
    OR (created_at = sqlc.arg(after_created_at) AND id > CAST(sqlc.arg(after_id) AS TEXT)))
ORDER BY created_at, id
LIMIT sqlc.arg(page_limit);

-- name: ListSessionFamilyWorkerPage :many
WITH RECURSIVE family(id) AS (
    SELECT CAST(sqlc.arg(root_session_id) AS TEXT)
    UNION
    SELECT s.id
    FROM sessions s
    JOIN family f ON (
        s.parent_session_id = f.id
        OR EXISTS (
            SELECT 1 FROM worker_jobs j
            WHERE j.parent_session_id = f.id
              AND j.child_session_id = s.id
              AND j.project_id = sqlc.arg(project_id)
        )
    )
    WHERE s.project_id = sqlc.arg(project_id)
)
SELECT w.id, w.project_id, w.workspace_root_id, w.workspace_path, w.workspace_key, w.delegation_id, w.leg_id, w.parent_session_id, w.source_tool_call_id, w.source_args_digest, w.child_session_id, w.workflow_run_id, w.workflow_phase, w.workflow_work_id,
       w.execution_target, w.runner_id, w.claimed_by, w.claim_token, w.attempt, w.heartbeat_at, w.lease_expires_at,
       w.agent_type, w.status, w.spawn_reason, w.prompt, w.brief, w.files_json, w.scope_json, w.result_json,
       w.error, w.failure_json, w.created_at, w.started_at, w.completed_at, w.workspace_baseline_id, w.workspace_overlay_id, w.workspace_relpath, w.merge_status,
       w.overlay_id, w.max_tool_loops, w.budget_request_json, w.tool_loops_used, w.tool_calls_used,
       w.cancel_requested_at, w.merge_claim_token, w.merge_heartbeat_at, w.merge_lease_expires_at, w.hold_reason, w.isolated_workspace
FROM worker_jobs w
WHERE w.project_id = sqlc.arg(project_id)
  AND w.parent_session_id IN (SELECT id FROM family)
  AND (CAST(sqlc.arg(status) AS TEXT) = '' OR w.status = sqlc.arg(status))
  AND w.created_at <= CAST(sqlc.arg(before_created_at) AS TEXT)
  AND (w.created_at > CAST(sqlc.arg(after_created_at) AS TEXT)
    OR (w.created_at = sqlc.arg(after_created_at) AND w.id > CAST(sqlc.arg(after_id) AS TEXT)))
ORDER BY w.created_at, w.id
LIMIT sqlc.arg(page_limit);

-- The first round without an outcome that a settled round led to, passing
-- through rounds that ended before they ran.
-- name: GetFollowingUnfinishedRoundJob :one
WITH RECURSIVE following(worker_id, next_round) AS (
    SELECT origin.worker_id, origin.next_round FROM worker_rounds origin WHERE origin.job_id = sqlc.arg(job_id)
    UNION ALL
    SELECT r.worker_id, r.next_round
    FROM following f
    JOIN worker_rounds r ON r.worker_id = f.worker_id AND r.ordinal = f.next_round
    JOIN worker_jobs j ON j.id = r.job_id
    WHERE j.status IN (
        -- codegen:WorkerStatus.terminal:start
        'complete', 'failed', 'canceled'
        -- codegen:WorkerStatus.terminal:end
    )
)
SELECT r.job_id
FROM following f
JOIN worker_rounds r ON r.worker_id = f.worker_id AND r.ordinal = f.next_round
JOIN worker_jobs j ON j.id = r.job_id
WHERE j.status NOT IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
);

-- name: InsertWorkerPrerequisite :exec
INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES (?, ?);

-- name: ListWorkerDependents :many
SELECT DISTINCT dependency.worker_job_id FROM worker_prerequisites dependency
JOIN worker_jobs consumer ON consumer.id = dependency.worker_job_id
WHERE (consumer.status = 'pending' OR consumer.hold_reason = 'pause')
  AND (
    dependency.prerequisite_id = sqlc.arg(prerequisite_id)
    OR EXISTS (
      SELECT 1 FROM worker_rounds target
      JOIN worker_rounds sibling ON sibling.worker_id = target.worker_id
      WHERE target.job_id = sqlc.arg(prerequisite_id)
        AND sibling.job_id = dependency.prerequisite_id
    )
  )
ORDER BY dependency.worker_job_id;

-- name: ListBlockedWorkerPrerequisites :many
-- A job-only producer that failed, canceled, stopped partial, or whose changes
-- were rejected/orphaned cannot supply its dependent. A long-lived producer is
-- reported when closed while not ready, when its latest round is settled and
-- its latest result that changed anything was rejected/orphaned, or when its
-- latest round settled complete/open and its latest changed result is shelved.
SELECT DISTINCT consumer.id AS consumer_id, dependency.prerequisite_id AS producer_job_id,
    upstream.id AS blocking_job_id,
    CAST(CASE
        WHEN origin.job_id IS NOT NULL AND producer.closed_at IS NOT NULL THEN 'closed'
        WHEN origin.job_id IS NULL AND (
            upstream.status IN (
                -- codegen:WorkerStatus.unsuccessful:start
                'failed', 'canceled'
                -- codegen:WorkerStatus.unsuccessful:end
            )
            OR (upstream.status =
                -- codegen:WorkerStatus=complete:start
                'complete'
                -- codegen:WorkerStatus=complete:end
                AND COALESCE(json_extract(upstream.result_json, '$.status'), '') NOT IN (
                -- codegen:WorkerSummaryStatus.satisfies_dependents:start
                'complete', 'open'
                -- codegen:WorkerSummaryStatus.satisfies_dependents:end
            ))
        ) THEN 'failed'
        WHEN origin.job_id IS NOT NULL AND state.latest_changed_state = 'rejected' THEN 'rejected'
        WHEN origin.job_id IS NOT NULL AND state.latest_changed_state = 'shelved' THEN 'shelved'
        ELSE 'rejected'
    END AS TEXT) AS reason
FROM worker_prerequisites dependency
JOIN worker_jobs consumer ON consumer.id = dependency.worker_job_id
LEFT JOIN worker_rounds origin ON origin.job_id = dependency.prerequisite_id
LEFT JOIN workers producer ON producer.id = origin.worker_id
LEFT JOIN worker_assignment_state state ON state.worker_id = origin.worker_id
JOIN worker_jobs upstream ON upstream.id = COALESCE(NULLIF(state.latest_job_id, ''), dependency.prerequisite_id)
WHERE consumer.status = 'pending' AND (
  (origin.job_id IS NULL AND (
    upstream.status IN (
        -- codegen:WorkerStatus.unsuccessful:start
        'failed', 'canceled'
        -- codegen:WorkerStatus.unsuccessful:end
    ) OR
    (upstream.status = 'complete' AND (
      COALESCE(json_extract(upstream.result_json, '$.status'), '') NOT IN (
          -- codegen:WorkerSummaryStatus.satisfies_dependents:start
          'complete', 'open'
          -- codegen:WorkerSummaryStatus.satisfies_dependents:end
        ) OR
      (json_extract(upstream.scope_json, '$.mode') =
          -- codegen:TaskScopeMode=write:start
          'write'
          -- codegen:TaskScopeMode=write:end
        AND upstream.merge_status IN (
          -- codegen:WorkerMergeStatus.refused:start
          'orphaned', 'rejected'
          -- codegen:WorkerMergeStatus.refused:end
      ))
    ))
  )) OR
  (origin.job_id IS NOT NULL AND (
    (producer.closed_at IS NOT NULL
      AND (upstream.status !=
          -- codegen:WorkerStatus=complete:start
          'complete'
          -- codegen:WorkerStatus=complete:end
        OR COALESCE(json_extract(upstream.result_json, '$.status'), '') NOT IN (
          -- codegen:WorkerSummaryStatus.satisfies_dependents:start
          'complete', 'open'
          -- codegen:WorkerSummaryStatus.satisfies_dependents:end
          )
        OR (json_extract(upstream.scope_json, '$.mode') =
          -- codegen:TaskScopeMode=write:start
          'write'
          -- codegen:TaskScopeMode=write:end
          AND COALESCE(upstream.merge_status, '') NOT IN (
          -- codegen:WorkerMergeStatus.available:start
          'merged', 'aborted'
          -- codegen:WorkerMergeStatus.available:end
          ))
        OR COALESCE(state.latest_round_unsettled, 0) != 0
        OR COALESCE(state.has_unlanded_changes, 0) != 0
        OR COALESCE(state.latest_changed_state, '') NOT IN ('',
          -- codegen:ChangeState=landed:start
          'landed'
          -- codegen:ChangeState=landed:end
          ))
    ) OR
    (state.latest_round_unsettled = 0 AND (
      state.latest_changed_state = 'rejected'
      OR (upstream.status =
          -- codegen:WorkerStatus=complete:start
          'complete'
          -- codegen:WorkerStatus=complete:end
        AND COALESCE(json_extract(upstream.result_json, '$.status'), '') IN (
          -- codegen:WorkerSummaryStatus.satisfies_dependents:start
          'complete', 'open'
          -- codegen:WorkerSummaryStatus.satisfies_dependents:end
        )
        AND state.latest_changed_state = 'shelved')
    ))
  ))
)
ORDER BY consumer.id;

-- name: WorkerPrerequisiteStates :many
SELECT dependency.prerequisite_id AS id,
       upstream.status,
       upstream.scope_json,
       upstream.result_json,
       upstream.merge_status,
       upstream.id AS current_job_id,
       COALESCE(current_round.review_subject_json, '') AS review_subject_json,
       CAST(COALESCE(state.latest_round_unsettled, 0) AS INTEGER) AS latest_round_unsettled,
       CAST(COALESCE(state.has_unlanded_changes, 0) AS INTEGER) AS has_unlanded_changes,
       CAST(COALESCE(state.latest_changed_state, '') AS TEXT) AS latest_changed_state
FROM worker_prerequisites dependency
LEFT JOIN worker_rounds origin ON origin.job_id = dependency.prerequisite_id
LEFT JOIN worker_assignment_state state ON state.worker_id = origin.worker_id
JOIN worker_jobs upstream ON upstream.id = COALESCE(NULLIF(state.latest_job_id, ''), dependency.prerequisite_id)
LEFT JOIN worker_rounds current_round ON current_round.job_id = upstream.id
WHERE dependency.worker_job_id = ? ORDER BY dependency.prerequisite_id;

-- name: ListFailedWorkerFindingNotes :many
WITH RECURSIVE ancestors(id,parent_session_id) AS (
    SELECT s.id,s.parent_session_id FROM sessions s
    JOIN worker_jobs w ON w.parent_session_id = s.id WHERE w.id = sqlc.arg(job_id)
    UNION ALL
    SELECT s.id,s.parent_session_id FROM sessions s JOIN ancestors a ON s.id = a.parent_session_id
)
SELECT f.id, f.summary, f.ref, COUNT(*) OVER () AS total
FROM findings f JOIN ancestors a ON a.id = f.session_id AND a.parent_session_id IS NULL
WHERE f.agent = sqlc.arg(job_id)
ORDER BY f.id LIMIT 8;

-- name: LatestAcceptedWorkerReport :one
SELECT CAST(json_extract(m.tool_result_json,'$.worker_report') AS TEXT) AS acceptance, m.ts AS accepted_at
FROM messages m JOIN worker_jobs w ON m.session_id = w.child_session_id AND m.worker_job_id = w.id
WHERE w.id = sqlc.arg(job_id) AND m.role = 'tool'
  AND json_extract(m.tool_result_json, '$.tool') = 'complete_leg'
  AND json_extract(m.tool_result_json, '$.outcome') = 'completed'
  AND json_extract(m.tool_result_json, '$.worker_report.worker_id') = w.id
ORDER BY m.ord DESC LIMIT 1;

-- name: GetWorkerCompletionSubject :one
SELECT CAST(COALESCE(j.parent_session_id, '') AS TEXT) AS parent_session_id,
       CAST(COALESCE(j.child_session_id, '') AS TEXT) AS child_session_id,
       CAST(COALESCE(j.leg_id, '') AS TEXT) AS leg_id,
       CAST(COALESCE(j.delegation_id, '') AS TEXT) AS delegation_id,
       CAST(COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = j.id), 0) AS INTEGER) AS round,
       j.attempt
FROM worker_jobs j
WHERE j.id = ?;

-- A rewind that removes a round's dispatch also accounts for its result, so
-- nothing raises it again. An open decision or change still asks for an answer.
-- name: AccountWorkerResultsFromSessionOrd :exec
INSERT INTO worker_result_dispositions (result_id, worker_id, accounted_operation_id, accounted_at)
SELECT r.result_id, r.worker_id, sqlc.arg(operation_id), sqlc.arg(accounted_at)
FROM messages m
JOIN worker_round_changes r ON r.job_id = json_extract(NULLIF(m.tool_result_json, ''), '$.dispatch.worker_id')
JOIN worker_jobs j ON j.id = r.job_id AND j.parent_session_id = m.session_id
LEFT JOIN worker_decisions d ON d.job_id = j.id
WHERE m.session_id = sqlc.arg(session_id) AND m.ord >= sqlc.arg(ord)
  AND r.settled_at IS NOT NULL AND r.result_id IS NOT NULL AND d.job_id IS NULL
  AND NOT (r.file_result AND COALESCE(r.change_state, '') = '')
ON CONFLICT (result_id) DO UPDATE SET
    accounted_operation_id = excluded.accounted_operation_id,
    accounted_at = excluded.accounted_at
WHERE worker_result_dispositions.accounted_at IS NULL;
