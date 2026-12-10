UPDATE watch_runs
		 SET status = ?, session_id = CASE WHEN ? != '' THEN ? ELSE session_id END, ended_at = ?
		 WHERE run_id = ? AND status IN (
		   -- codegen:WatchRunStatus.unsettled:start
		   'pending', 'queued', 'running', 'waiting_for_owner'
		   -- codegen:WatchRunStatus.unsettled:end
		 )
