SELECT p.trace_events,p.trace_bytes,CASE WHEN p.state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
) THEN 1 ELSE 0 END,(SELECT count(*) FROM invocation_program_progress WHERE program_id=p.id AND state='running'),(SELECT count(*) FROM invocation_program_executions WHERE program_id=p.id AND state IN (
  -- codegen:InvocationExecutionState.active:start
  'prepared', 'waiting', 'running'
  -- codegen:InvocationExecutionState.active:end
)),(SELECT COALESCE(MAX(ordinal),0) FROM invocation_program_executions WHERE program_id=p.id) FROM invocation_programs p WHERE p.id=?
