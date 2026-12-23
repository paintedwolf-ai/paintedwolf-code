SELECT id, session_id, project_id, COALESCE(winner_json, '{"kind":"timer","outcome":"timed_out"}')
		FROM wait_leases
		WHERE worker_job_id IS NULL AND status IN (
		  -- codegen:WaitLeaseStatus.woken:start
		  'resolved', 'timed_out'
		  -- codegen:WaitLeaseStatus.woken:end
		) AND resume_delivered_at IS NULL
		ORDER BY resolved_at, id
