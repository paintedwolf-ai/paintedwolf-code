SELECT spend_limit_usd, allow_unpriced FROM watch_runs
		 WHERE session_id = ? AND status IN (
		   -- codegen:WatchRunStatus.in_session:start
		   'running', 'waiting_for_owner'
		   -- codegen:WatchRunStatus.in_session:end
		 )
		 ORDER BY created_at DESC LIMIT 1
