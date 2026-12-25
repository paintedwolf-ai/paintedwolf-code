DROP INDEX IF EXISTS idx_worker_jobs_pending_overlay;
CREATE INDEX IF NOT EXISTS idx_worker_jobs_pending_overlay
    ON worker_jobs(created_at, id) WHERE merge_status = 'pending';

DROP VIEW IF EXISTS undecided_worker_overlays;
CREATE VIEW IF NOT EXISTS undecided_worker_overlays AS
SELECT id, project_id, parent_session_id, COALESCE(workspace_relpath, '') AS workspace_relpath, created_at
FROM worker_jobs
WHERE merge_status = 'pending';
