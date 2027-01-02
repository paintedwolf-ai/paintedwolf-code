SELECT run_id, COALESCE(started_at, ''), created_at FROM watch_runs WHERE session_id = ? AND status IN (
  -- codegen:WatchRunStatus.in_session:start
  'running', 'waiting_for_owner'
  -- codegen:WatchRunStatus.in_session:end
)
