DROP INDEX IF EXISTS idx_worker_jobs_pending_overlay;
CREATE INDEX IF NOT EXISTS idx_worker_jobs_pending_overlay
    ON worker_jobs(created_at, id) WHERE merge_status = 'pending';

DROP VIEW IF EXISTS undecided_worker_overlays;
DROP VIEW IF EXISTS landable_worker_overlays;
CREATE VIEW IF NOT EXISTS landable_worker_overlays AS
SELECT id, project_id, parent_session_id, COALESCE(workspace_relpath, '') AS workspace_relpath, created_at
FROM worker_jobs
WHERE status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
)
  AND json_valid(scope_json)
  AND json_type(scope_json, '$.mode') = 'text'
  AND json_extract(scope_json, '$.mode') = 'write'
  AND TRIM(COALESCE(workspace_relpath, '')) != ''
  AND merge_status = 'pending';

CREATE VIEW IF NOT EXISTS undecided_worker_overlays AS
SELECT l.id, l.project_id, l.parent_session_id, l.workspace_relpath, l.created_at
FROM landable_worker_overlays l
WHERE NOT EXISTS (
    SELECT 1
    FROM worker_results r
    JOIN worker_result_dispositions d ON d.result_id = r.id
    WHERE r.worker_job_id = l.id
      AND COALESCE(d.change_state, '') != ''
);
