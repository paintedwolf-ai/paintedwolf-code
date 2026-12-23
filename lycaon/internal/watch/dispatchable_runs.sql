SELECT run_id,scheduled_for,created_at FROM watch_runs WHERE project_id=? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
) AND reserved_at IS NULL
