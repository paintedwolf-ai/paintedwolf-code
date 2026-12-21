UPDATE watch_runs
 SET status = ?,reserved_at=NULL, session_id = CASE WHEN ? != '' THEN ? ELSE session_id END, ended_at = ?
 WHERE run_id = ? AND status IN (
   -- codegen:WatchRunStatus.unsettled:start
   'pending', 'queued', 'running', 'waiting_for_owner'
   -- codegen:WatchRunStatus.unsettled:end
 ) AND (?='' OR session_id IS NULL OR session_id=?)
