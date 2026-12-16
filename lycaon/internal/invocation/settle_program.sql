UPDATE invocation_programs SET state=?,status_code=?,stop_code=?,detail_ref=?,settled_at=? WHERE id=? AND state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
)
