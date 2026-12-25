o.stream IN (
  -- codegen:InvocationOutputStream.process:start
  'stdout', 'stderr'
  -- codegen:InvocationOutputStream.process:end
) AND NOT EXISTS (SELECT 1 FROM invocation_program_outputs later WHERE later.program_id=o.program_id AND later.execution_id=o.execution_id AND later.stream=o.stream AND (later.created_at>o.created_at OR (later.created_at=o.created_at AND later.id>o.id)))
