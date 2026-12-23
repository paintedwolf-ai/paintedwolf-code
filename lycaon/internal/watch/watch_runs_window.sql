SELECT run_id,watch_id,project_id,run_key,status,
 scheduled_for,COALESCE(session_id,''),missed_count,condition_detail_json,
 '','', spend_limit_usd,allow_unpriced,
 created_at,COALESCE(started_at,''),COALESCE(ended_at,''),sequence,watch_name,
 COALESCE((SELECT state FROM watch_registrations WHERE watch_id=watch_runs.watch_id),'deleted'),
 COALESCE(reserved_at,'') FROM watch_runs
 WHERE project_id=? AND status IN (
   -- codegen:WatchRunStatus.unsettled:start
   'pending', 'queued', 'running', 'waiting_for_owner'
   -- codegen:WatchRunStatus.unsettled:end
 )
UNION ALL
SELECT run_id,watch_id,project_id,run_key,status,
 scheduled_for,COALESCE(session_id,''),missed_count,condition_detail_json,
 '','', spend_limit_usd,allow_unpriced,
 created_at,COALESCE(started_at,''),COALESCE(ended_at,''),sequence,watch_name,
 COALESCE((SELECT state FROM watch_registrations WHERE watch_id=watch_runs.watch_id),'deleted'),
 COALESCE(reserved_at,'') FROM watch_runs
 WHERE project_id=? AND ended_at IS NOT NULL AND rtrim(ended_at,'Z')>rtrim(?,'Z')
