SELECT r.run_id
		FROM watch_runs r
		JOIN watch_registrations wr ON wr.watch_id = r.watch_id
		WHERE r.project_id = ? AND r.status IN (
		  -- codegen:WatchRunStatus.not_started:start
		  'pending', 'queued'
		  -- codegen:WatchRunStatus.not_started:end
		)
		ORDER BY r.scheduled_for ASC, wr.created_at ASC, r.created_at ASC
