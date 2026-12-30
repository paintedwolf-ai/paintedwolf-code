DROP TRIGGER IF EXISTS worker_parent_gen_deliveries_insert;
DROP TRIGGER IF EXISTS worker_parent_gen_deliveries_delete;
DROP TRIGGER IF EXISTS worker_parent_gen_decisions_update;

ALTER TABLE worker_results ADD COLUMN delivered_at TEXT;
ALTER TABLE worker_decisions ADD COLUMN id TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_decisions ADD COLUMN delivered_at TEXT;

UPDATE worker_decisions
SET id = 'migrated-decision-' || job_id || '-' || child_session_id
WHERE id = '';

UPDATE worker_results
SET delivered_at = (
    SELECT wod.delivered_at
    FROM worker_outcome_deliveries wod
    WHERE wod.worker_job_id = worker_results.worker_job_id
)
WHERE EXISTS (
    SELECT 1
    FROM worker_outcome_deliveries wod
    WHERE wod.worker_job_id = worker_results.worker_job_id
);

UPDATE worker_decisions
SET delivered_at = (
    SELECT wod.delivered_at
    FROM worker_outcome_deliveries wod
    WHERE wod.worker_job_id = worker_decisions.job_id
)
WHERE EXISTS (
    SELECT 1
    FROM worker_jobs wj
    JOIN worker_outcome_deliveries wod ON wod.worker_job_id = wj.id
    WHERE wj.id = worker_decisions.job_id
      AND wj.status = 'held'
      AND wj.hold_reason = 'decision'
);

-- Synthesize missing terminal worker_results only where status is explainable.
-- Never transfer an old delivery receipt onto a migration-synthesized failure.
-- Unexplained terminal records remain without a row so readers surface that job as unreadable.
INSERT INTO worker_results (id, worker_job_id, status, result_json, error, failure_json, created_at, delivered_at)
SELECT
    'migrated-result-' || wj.id,
    wj.id,
    wj.status,
    CASE
        WHEN wj.result_json IS NOT NULL AND wj.result_json != '' THEN wj.result_json
        WHEN wj.status = 'canceled' THEN '{"status":"canceled"}'
        ELSE NULL
    END,
    wj.error,
    wj.failure_json,
    COALESCE(wj.completed_at, wj.updated_at, wj.created_at),
    CASE
        WHEN wj.status = 'failed' THEN NULL
        ELSE (SELECT wod.delivered_at FROM worker_outcome_deliveries wod WHERE wod.worker_job_id = wj.id)
    END
FROM worker_jobs wj
WHERE wj.status IN ('complete', 'failed', 'canceled')
  AND NOT EXISTS (SELECT 1 FROM worker_results wr WHERE wr.worker_job_id = wj.id)
  AND (
      wj.status = 'canceled'
      OR (wj.status = 'failed' AND (wj.error != '' OR (wj.failure_json IS NOT NULL AND wj.failure_json != '')))
      OR (wj.status = 'complete' AND wj.result_json IS NOT NULL AND wj.result_json != '')
  );

DROP TABLE worker_outcome_deliveries;

CREATE VIEW IF NOT EXISTS worker_current_outcomes AS
SELECT
    wj.id AS worker_job_id,
    wj.project_id,
    COALESCE(wj.parent_session_id, '') AS parent_session_id,
    'result' AS outcome_kind,
    wr.id AS outcome_id,
    wr.delivered_at AS delivered_at,
    wj.completed_at,
    wj.created_at
FROM worker_jobs wj
LEFT JOIN worker_results wr ON wr.worker_job_id = wj.id
WHERE wj.status IN ('complete', 'failed', 'canceled')
UNION ALL
SELECT
    wj.id AS worker_job_id,
    wj.project_id,
    COALESCE(wj.parent_session_id, '') AS parent_session_id,
    'decision' AS outcome_kind,
    wd.id AS outcome_id,
    wd.delivered_at AS delivered_at,
    wj.completed_at,
    wj.created_at
FROM worker_jobs wj
LEFT JOIN worker_decisions wd ON wd.job_id = wj.id
WHERE wj.status = 'held'
  AND wj.hold_reason = 'decision';

CREATE TRIGGER worker_parent_gen_results_update AFTER UPDATE OF delivered_at ON worker_results
WHEN OLD.delivered_at IS NOT NEW.delivered_at
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_update AFTER UPDATE OF id, job_id, decision_json, delivered_at ON worker_decisions
WHEN OLD.id IS NOT NEW.id
  OR OLD.job_id IS NOT NEW.job_id
  OR OLD.decision_json IS NOT NEW.decision_json
  OR OLD.delivered_at IS NOT NEW.delivered_at
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.job_id);
END;
