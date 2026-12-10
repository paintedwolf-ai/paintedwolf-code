UPDATE wait_leases SET status = ?, reason = reason || ' (' || ? || ')', updated_at = ?, resolved_at = COALESCE(resolved_at, ?)
 WHERE session_id = ? AND (status = 'armed' OR (worker_job_id IS NULL AND status IN (
   -- codegen:WaitLeaseStatus.woken:start
   'resolved', 'timed_out'
   -- codegen:WaitLeaseStatus.woken:end
 ) AND resume_delivered_at IS NULL))
