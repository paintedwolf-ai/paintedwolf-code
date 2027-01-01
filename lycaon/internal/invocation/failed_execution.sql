-- A pipeline that ran no operation of its own, and the verify that judged it,
-- end nonzero because a command inside the pipeline failed. That command is the
-- failure. ?1 is the program.
(e.status_code <> 0
AND NOT (e.owner_invoked = 0 AND e.id IN (
  SELECT parent_execution_id FROM invocation_program_executions WHERE program_id = ?1 AND status_code <> 0
))
AND NOT (e.native_command = 'verify' AND e.parent_execution_id IN (
  SELECT p.id FROM invocation_program_executions f JOIN invocation_program_executions p ON p.program_id = f.program_id AND p.id = f.parent_execution_id
  WHERE f.program_id = ?1 AND f.status_code <> 0 AND f.native_command <> 'verify'
)))
