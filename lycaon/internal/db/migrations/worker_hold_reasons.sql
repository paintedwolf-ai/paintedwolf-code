ALTER TABLE workflow_runs ADD COLUMN holds_workers INTEGER NOT NULL DEFAULT 0 CHECK (holds_workers IN (0, 1));
UPDATE workflow_runs SET holds_workers = 1 WHERE status = 'paused';

-- The released column status said only that a job is held. Its reason comes from
-- its result: a worker that asked the person waits for the answer, and every
-- other held job was held by a pause. The constraint of the new column needs
-- the reason in the same write as the status, so held jobs leave it meanwhile.
CREATE TABLE worker_jobs_held_before AS
    SELECT id, CASE WHEN json_extract(NULLIF(result_json, ''), '$.status') = 'needs_decision'
        THEN 'decision' ELSE 'pause' END AS reason
    FROM worker_jobs
    WHERE status = 'held'
        OR (status = 'pending' AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE holds_workers = 1));
UPDATE worker_jobs SET status = 'waiting' WHERE id IN (SELECT id FROM worker_jobs_held_before);
ALTER TABLE worker_jobs ADD COLUMN hold_reason TEXT NOT NULL DEFAULT '' CHECK (hold_reason IN ('',
        -- values:internal/workerstate.HoldReason
        'round', 'pause', 'decision'
    )) CHECK ((hold_reason != '') = (status = 'held'));
UPDATE worker_jobs SET status = 'held',
    hold_reason = (SELECT reason FROM worker_jobs_held_before WHERE id = worker_jobs.id)
WHERE id IN (SELECT id FROM worker_jobs_held_before);
DROP TABLE worker_jobs_held_before;

-- A run whose pause holds its workers has no pending job: whatever makes a job
-- ready meanwhile leaves it held for the pause.
CREATE TRIGGER worker_jobs_held_by_pause_insert AFTER INSERT ON worker_jobs
WHEN NEW.status = 'pending' AND EXISTS (SELECT 1 FROM workflow_runs WHERE id = NEW.workflow_run_id AND holds_workers = 1)
BEGIN UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = NEW.id; END;
CREATE TRIGGER worker_jobs_held_by_pause_update AFTER UPDATE OF status ON worker_jobs
WHEN NEW.status = 'pending' AND EXISTS (SELECT 1 FROM workflow_runs WHERE id = NEW.workflow_run_id AND holds_workers = 1)
BEGIN UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = NEW.id; END;
-- Only a paused run holds its workers. Whatever ends the pause, the run going on
-- or ending, lets them go in the same write.
CREATE TRIGGER workflow_runs_release_workers AFTER UPDATE OF status, holds_workers ON workflow_runs
WHEN NEW.holds_workers = 1 AND NEW.status != 'paused'
BEGIN
    UPDATE workflow_runs SET holds_workers = 0 WHERE id = NEW.id;
    UPDATE worker_jobs SET status = 'pending', hold_reason = ''
    WHERE workflow_run_id = NEW.id AND hold_reason = 'pause' AND cancel_requested_at IS NULL;
END;
