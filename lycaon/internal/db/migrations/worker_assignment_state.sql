CREATE VIEW IF NOT EXISTS worker_assignment_state AS
SELECT
    w.id AS worker_id,
    CAST(COALESCE((
        SELECT latest.job_id
        FROM worker_rounds latest
        WHERE latest.worker_id = w.id
        ORDER BY latest.ordinal DESC
        LIMIT 1
    ), '') AS TEXT) AS latest_job_id,
    CAST(COALESCE((
        SELECT CASE WHEN latest.settled_at IS NULL THEN 1 ELSE 0 END
        FROM worker_rounds latest
        WHERE latest.worker_id = w.id
        ORDER BY latest.ordinal DESC
        LIMIT 1
    ), 0) AS INTEGER) AS latest_round_unsettled,
    CAST(EXISTS (
        SELECT 1
        FROM worker_rounds r
        JOIN worker_jobs rj ON rj.id = r.job_id
        LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
        LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
        WHERE r.worker_id = w.id
          AND r.settled_at IS NOT NULL
          AND (
              (r.checkpoint_id != '' AND res.id IS NOT NULL AND (
                  COALESCE(d.change_state, '') = 'shelved'
                  OR (COALESCE(d.change_state, '') = '' AND COALESCE(rj.merge_status, '') != 'merged' AND COALESCE(rj.merge_status, '') NOT IN (
                      -- codegen:WorkerMergeStatus.refused:start
                      'orphaned', 'rejected'
                      -- codegen:WorkerMergeStatus.refused:end
                  ))
              ))
              OR (COALESCE(r.checkpoint_id, '') = '' AND json_extract(rj.scope_json, '$.mode') = 'write' AND (
                  (COALESCE(d.change_state, '') = 'shelved' AND COALESCE(rj.merge_status, '') NOT IN ('',
                      -- codegen:WorkerMergeStatus=aborted:start
                      'aborted'
                      -- codegen:WorkerMergeStatus=aborted:end
                  ))
                  OR (COALESCE(d.change_state, '') = '' AND COALESCE(rj.merge_status, '') IN (
                      -- codegen:WorkerMergeStatus.in_flight:start
                      'pending', 'applying', 'rebasing'
                      -- codegen:WorkerMergeStatus.in_flight:end
                  ))
              ))
          )
    ) AS INTEGER) AS has_unlanded_changes,
    CAST(COALESCE((
        SELECT CASE
            WHEN COALESCE(d.change_state, '') = 'landed' THEN 'landed'
            WHEN COALESCE(d.change_state, '') = 'shelved' THEN 'shelved'
            WHEN COALESCE(d.change_state, '') = 'rejected' THEN 'rejected'
            WHEN COALESCE(rj.merge_status, '') = 'merged' THEN 'landed'
            WHEN COALESCE(rj.merge_status, '') IN (
                -- codegen:WorkerMergeStatus.refused:start
                'orphaned', 'rejected'
                -- codegen:WorkerMergeStatus.refused:end
            ) THEN 'rejected'
            ELSE 'open'
        END
        FROM worker_rounds r
        JOIN worker_jobs rj ON rj.id = r.job_id
        LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
        LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
        WHERE r.worker_id = w.id
          AND r.settled_at IS NOT NULL
          AND (
              r.checkpoint_id != ''
              OR (json_extract(rj.scope_json, '$.mode') = 'write' AND COALESCE(rj.merge_status, '') NOT IN ('',
                  -- codegen:WorkerMergeStatus=aborted:start
                  'aborted'
                  -- codegen:WorkerMergeStatus=aborted:end
              ))
          )
        ORDER BY r.ordinal DESC
        LIMIT 1
    ), '') AS TEXT) AS latest_changed_state
FROM workers w;
