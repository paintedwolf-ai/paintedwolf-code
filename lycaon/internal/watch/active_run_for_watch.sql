SELECT run_id FROM watch_runs WHERE watch_id = ? AND status IN (
  -- codegen:WatchRunStatus.unsettled:start
  'pending', 'queued', 'running', 'waiting_for_owner'
  -- codegen:WatchRunStatus.unsettled:end
) ORDER BY created_at DESC,run_id LIMIT 1
