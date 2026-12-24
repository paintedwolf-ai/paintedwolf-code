SELECT r.session_id FROM projects p JOIN watch_runs r ON r.project_id = p.id
 WHERE r.session_id IS NOT NULL AND r.status IN (
   -- codegen:WatchRunStatus.in_session:start
   'running', 'waiting_for_owner'
   -- codegen:WatchRunStatus.in_session:end
 )
