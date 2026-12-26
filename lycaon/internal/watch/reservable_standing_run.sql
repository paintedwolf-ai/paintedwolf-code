SELECT status, COALESCE(session_id,'') FROM watch_runs WHERE run_id=? AND config_generation=? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
) AND reserved_at IS NULL
