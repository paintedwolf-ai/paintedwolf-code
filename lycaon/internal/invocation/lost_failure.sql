-- A lost failure is an execution that failed (nonzero, not closed early by its
-- reader, not a complete catalog comparison/nothing-found exit) and whose
-- failure the program did not handle (not in a condition, negation, or left
-- side of && / ||). A wrapper (function, subshell, pipeline) whose own status
-- was not handled still counts when its child's failure was handled (e.g.
-- `(false && true); go test`), while a wrapper whose unhandled child already
-- explains the status is not double-counted.
-- ?1 is the program.
(e.status_code <> 0 AND e.consumer_closed = 0 AND e.failure_handled = 0
AND NOT (e.state = 'completed' AND e.complete = 1 AND e.publication_eligible = 1 AND e.conflict_path = '' AND e.stop_code = '' AND e.host_stop_code = '')
AND NOT (e.owner_invoked = 0 AND (e.id, e.status_code) IN (
  SELECT parent_execution_id, status_code FROM invocation_program_executions
  WHERE program_id = ?1 AND status_code <> 0 AND consumer_closed = 0 AND failure_handled = 0
))
AND NOT (e.evidence_kind = 'redirect_open_failed' AND e.evidence_ref <> '' AND EXISTS (
  SELECT 1 FROM invocation_program_executions f
  WHERE f.program_id = ?1 AND f.id = e.evidence_ref AND f.status_code <> 0 AND f.consumer_closed = 0 AND f.failure_handled = 0
))
AND NOT (e.native_command = 'verify' AND e.evidence_ref <> '' AND e.evidence_ref = e.parent_execution_id AND EXISTS (
  SELECT 1 FROM invocation_program_executions f
  JOIN invocation_program_nodes judged ON judged.program_id = f.program_id AND judged.node_id = f.node_id
  JOIN invocation_program_nodes verdict ON verdict.program_id = f.program_id AND verdict.node_id = e.node_id
  WHERE f.program_id = ?1 AND f.parent_execution_id = e.parent_execution_id AND f.status_code <> 0 AND f.consumer_closed = 0 AND f.failure_handled = 0
  AND judged.source_unit_id = verdict.source_unit_id AND judged.end_byte <= verdict.start_byte
)))
