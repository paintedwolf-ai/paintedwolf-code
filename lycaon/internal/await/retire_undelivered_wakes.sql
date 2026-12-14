UPDATE wait_leases SET resume_delivered_at = ?, updated_at = ?
			WHERE session_id = ? AND worker_job_id IS NULL AND status IN (
			  -- codegen:WaitLeaseStatus.woken:start
			  'resolved', 'timed_out'
			  -- codegen:WaitLeaseStatus.woken:end
			) AND resume_delivered_at IS NULL
