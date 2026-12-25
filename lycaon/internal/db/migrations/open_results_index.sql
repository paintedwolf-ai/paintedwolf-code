DROP INDEX IF EXISTS idx_worker_jobs_pending_overlay;
CREATE INDEX IF NOT EXISTS idx_worker_jobs_pending_overlay
    ON worker_jobs(created_at, id) WHERE status = 'complete' AND merge_status IN (
        -- codegen:WorkerMergeStatus.unclaimed:start
        'pending', 'rebasing'
        -- codegen:WorkerMergeStatus.unclaimed:end
    );
