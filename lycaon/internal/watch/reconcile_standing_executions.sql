SELECT r.run_id,COALESCE(r.session_id,''),r.status,COALESCE(p.status,''),CASE WHEN t.status IN (
  -- codegen:TurnStatus.unpublished:start
  'running', 'recovering'
  -- codegen:TurnStatus.unpublished:end
) AND NOT EXISTS(SELECT 1 FROM turn_attempts a WHERE a.id=t.active_attempt_id AND a.turn_id=t.id AND a.status='running') THEN '' ELSE COALESCE(t.status,'') END,
 EXISTS(SELECT 1 FROM checkpoints c WHERE c.id=r.checkpoint_id AND c.session_id=r.session_id AND c.status='pending'),
 r.created_session_id IS NOT NULL AND r.session_id IS NULL,
 r.started_at IS NULL AND r.billing_start_ns IS NULL AND NOT EXISTS(SELECT 1 FROM prompt_submissions p2 WHERE p2.id=r.run_id)
 FROM watch_runs r
 LEFT JOIN prompt_submissions p ON p.id=r.run_id AND p.session_id=r.session_id AND p.project_id=r.project_id AND p.origin='loop_wake'
 LEFT JOIN turn_submissions ts ON ts.submission_id=p.id
 LEFT JOIN turns t ON t.id=ts.turn_id AND t.session_id=r.session_id
 WHERE (? OR r.session_id=?) AND (r.status IN (
   -- codegen:WatchRunStatus.in_session:start
   'running', 'waiting_for_owner'
   -- codegen:WatchRunStatus.in_session:end
 ) OR
 (? AND (r.reserved_at IS NOT NULL OR (r.status IN (
   -- codegen:WatchRunStatus.not_started:start
   'pending', 'queued'
   -- codegen:WatchRunStatus.not_started:end
 ) AND r.created_session_id IS NOT NULL AND r.session_id IS NULL))))
