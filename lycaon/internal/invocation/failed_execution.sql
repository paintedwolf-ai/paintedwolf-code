-- A command that its reader stopped early did not fail. A pipeline that ran no
-- operation of its own, and the verify that judged it, end nonzero because a
-- command inside the pipeline failed; that command is the failure. A command
-- that never ran because its redirect failed to open names that redirect
-- execution in evidence_ref, so the failure is listed once at the redirect when
-- the redirect itself has a nonzero record. A construct that ended with another
-- status than any failure inside it failed by itself. A verify names the
-- pipeline it judged as its evidence; the command it judged comes before it.
-- ?1 is the program.
(e.status_code <> 0 AND e.consumer_closed = 0
AND NOT (e.owner_invoked = 0 AND (e.id, e.status_code) IN (
  SELECT parent_execution_id, status_code FROM invocation_program_executions WHERE program_id = ?1 AND status_code <> 0 AND consumer_closed = 0
))
AND NOT (e.evidence_kind = 'redirect_open_failed' AND e.evidence_ref <> '' AND EXISTS (
  SELECT 1 FROM invocation_program_executions f
  WHERE f.program_id = ?1 AND f.id = e.evidence_ref AND f.status_code <> 0 AND f.consumer_closed = 0
))
AND NOT (e.native_command = 'verify' AND e.evidence_ref <> '' AND e.evidence_ref = e.parent_execution_id AND EXISTS (
  SELECT 1 FROM invocation_program_executions f
  JOIN invocation_program_nodes judged ON judged.program_id = f.program_id AND judged.node_id = f.node_id
  JOIN invocation_program_nodes verdict ON verdict.program_id = f.program_id AND verdict.node_id = e.node_id
  WHERE f.program_id = ?1 AND f.parent_execution_id = e.parent_execution_id AND f.status_code <> 0 AND f.consumer_closed = 0
  AND judged.source_unit_id = verdict.source_unit_id AND judged.end_byte <= verdict.start_byte
)))
