UPDATE invocation_program_nodes SET state='untaken' WHERE program_id=? AND node_id=? AND state='not_started' AND EXISTS (SELECT 1 FROM invocation_programs p WHERE p.id=program_id AND p.state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
))
