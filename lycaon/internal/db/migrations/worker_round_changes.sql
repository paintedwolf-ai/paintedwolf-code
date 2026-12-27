CREATE VIEW worker_round_changes AS
SELECT facts.job_id, facts.history,
       (facts.history IN ('changed', 'unverified')) AS file_result
FROM (
    SELECT r.job_id,
           CASE
               WHEN r.checkpoint_id IS NOT NULL THEN
                   CASE WHEN r.checkpoint_id = '' THEN 'unchanged' ELSE 'changed' END
               WHEN l.id IS NOT NULL AND (
                   json_array_length(NULLIF(l.changed_paths_json, '')) > 0 OR
                   json_array_length(NULLIF(l.deleted_paths_json, '')) > 0
               ) THEN 'changed'
               WHEN d.change_state != '' OR j.merge_status IN (
                   -- codegen:WorkerMergeStatus.in_flight:start
                   'pending', 'applying', 'rebasing'
                   -- codegen:WorkerMergeStatus.in_flight:end
               ) THEN 'unverified'
               ELSE 'unknown'
           END AS history
    FROM worker_rounds r
    JOIN worker_jobs j ON j.id = r.job_id
    JOIN worker_results res ON res.worker_job_id = r.job_id
    LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
    LEFT JOIN landed_changes l ON l.id = d.landed_change_id AND l.worker_job_id = j.id
    WHERE r.settled_at IS NOT NULL
) facts;
