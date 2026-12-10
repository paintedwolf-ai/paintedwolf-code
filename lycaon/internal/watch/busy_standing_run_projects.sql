SELECT DISTINCT project_id FROM watch_runs WHERE status IN (
  -- codegen:WatchRunStatus.busies_project:start
  'pending', 'queued', 'running'
  -- codegen:WatchRunStatus.busies_project:end
)
