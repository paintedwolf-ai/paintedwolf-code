
		FROM wait_leases WHERE session_id = ? AND COALESCE(worker_job_id, '') = ?
		  AND status IN (
		    -- codegen:WaitLeaseStatus.resume_candidate:start
		    'resolved', 'timed_out', 'interrupted'
		    -- codegen:WaitLeaseStatus.resume_candidate:end
		  )
		ORDER BY resolved_at DESC, id DESC LIMIT 1
