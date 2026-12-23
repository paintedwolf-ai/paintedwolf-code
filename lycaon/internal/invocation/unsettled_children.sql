SELECT (SELECT count(*) FROM invocation_program_executions WHERE program_id=? AND state IN (
  -- codegen:InvocationExecutionState.active:start
  'prepared', 'waiting', 'running'
  -- codegen:InvocationExecutionState.active:end
))+(SELECT count(*) FROM invocation_program_progress WHERE program_id=? AND state='running')
