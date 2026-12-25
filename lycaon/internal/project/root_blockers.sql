SELECT (
                    SELECT COUNT(*) FROM sessions WHERE project_id = ? AND status = 'busy'
                ) + (
                    SELECT COUNT(*) FROM worker_jobs WHERE project_id = ? AND (
                        status IN (
                          -- codegen:WorkerStatus.unsettled:start
                          'pending', 'running', 'waiting', 'held'
                          -- codegen:WorkerStatus.unsettled:end
                        )
                        OR (status = 'complete' AND merge_status IN (
                          -- codegen:WorkerMergeStatus.in_flight:start
                          'pending', 'applying', 'rebasing'
                          -- codegen:WorkerMergeStatus.in_flight:end
                        ))
                    )
                )
