ALTER TABLE landed_changes ADD COLUMN undone_at TEXT;
DROP VIEW worker_round_changes;
CREATE VIEW worker_round_changes AS
SELECT facts.*,
       COALESCE(facts.changed, facts.awaiting_decision, 0) AS file_result
FROM (
    SELECT r.*, res.id AS result_id, d.change_state, l.undone_at, d.accounted_at, d.shelve_reason,
           CASE
               WHEN r.settled_at IS NULL OR j.id IS NULL OR res.id IS NULL THEN NULL
               WHEN r.checkpoint_id IS NOT NULL THEN
                   r.checkpoint_id != ''
               WHEN l.worker_job_id = j.id AND (
                   json_array_length(NULLIF(l.changed_paths_json, '')) > 0 OR
                   json_array_length(NULLIF(l.deleted_paths_json, '')) > 0
               ) THEN 1
           END AS changed,
           (r.settled_at IS NOT NULL AND j.id IS NOT NULL AND res.id IS NOT NULL AND (
               d.change_state != '' OR j.merge_status IN (
                   -- codegen:WorkerMergeStatus.in_flight:start
                   'pending', 'applying', 'rebasing'
                   -- codegen:WorkerMergeStatus.in_flight:end
               )
           )) AS awaiting_decision
    FROM worker_rounds r
    LEFT JOIN worker_jobs j ON j.id = r.job_id
    LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
    LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
    LEFT JOIN landed_changes l ON l.id = d.landed_change_id
) facts;
