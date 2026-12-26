SELECT (
                    SELECT COUNT(*) FROM sessions WHERE project_id = ? AND status = 'busy'
                ) + (
                    SELECT COUNT(*) FROM worker_jobs WHERE project_id = ? AND (
                        status IN (
                          -- codegen:WorkerStatus.unsettled:start
                          'pending', 'running', 'waiting', 'held'
                          -- codegen:WorkerStatus.unsettled:end
                        )
                        OR EXISTS (
                            SELECT 1 FROM landable_worker_overlays l WHERE l.id = worker_jobs.id
                        )
                    )
                )
