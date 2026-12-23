SELECT DISTINCT project_id FROM watch_runs WHERE status IN (
  -- codegen:WatchRunStatus.unsettled:start
  'pending', 'queued', 'running', 'waiting_for_owner'
  -- codegen:WatchRunStatus.unsettled:end
)
