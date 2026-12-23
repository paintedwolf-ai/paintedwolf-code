UPDATE watch_runs SET status = 'canceled', reserved_at=NULL,ended_at = ? WHERE watch_id = ? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
)
