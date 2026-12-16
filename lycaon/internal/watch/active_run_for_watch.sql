SELECT run_id FROM watch_runs WHERE watch_id = ? AND status IN (
  -- codegen:WatchRunStatus.active:start
  'queued', 'running', 'waiting_for_owner'
  -- codegen:WatchRunStatus.active:end
) ORDER BY created_at DESC LIMIT 1
