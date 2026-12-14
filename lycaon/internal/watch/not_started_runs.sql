SELECT run_id FROM watch_runs WHERE watch_id = ? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
)
