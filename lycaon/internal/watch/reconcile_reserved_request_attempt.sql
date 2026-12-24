SELECT
 EXISTS(SELECT 1 FROM model_outputs WHERE session_id=? AND turn_attempt_id=? AND iteration=?),
 EXISTS(SELECT 1 FROM turn_attempts a JOIN turns t ON t.id=a.turn_id
 WHERE t.session_id=? AND t.active_attempt_id=a.id AND t.status IN (
   -- codegen:TurnStatus.unpublished:start
   'running', 'recovering'
   -- codegen:TurnStatus.unpublished:end
 )
 AND a.id=? AND a.status='running')
