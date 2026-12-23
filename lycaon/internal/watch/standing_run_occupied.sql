SELECT EXISTS(SELECT 1 FROM watch_runs
 WHERE (watch_id=? OR session_id=?) AND (reserved_at IS NOT NULL OR status IN (
   -- codegen:WatchRunStatus.in_session:start
   'running', 'waiting_for_owner'
   -- codegen:WatchRunStatus.in_session:end
 )))
