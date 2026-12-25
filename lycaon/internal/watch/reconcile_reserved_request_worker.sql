SELECT status IN (
  -- codegen:WorkerStatus.terminal:start
  'complete', 'failed', 'canceled'
  -- codegen:WorkerStatus.terminal:end
) FROM worker_jobs WHERE child_session_id=? AND id=?
