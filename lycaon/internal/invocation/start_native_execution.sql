UPDATE invocation_program_executions SET state='running',owner_started=1,effect_certainty='unknown',reviewed_arguments_digest=?,reviewed_arguments_ref=?,reviewed_arguments_representation=?,native_command=?,effect_mode=?,effect_classes_json=? WHERE id=? AND program_id=? AND node_id=? AND parent_execution_id=? AND actor_id=? AND scope_json=? AND definition_digest=? AND state IN (
  -- codegen:InvocationExecutionState.startable:start
  'prepared', 'waiting'
  -- codegen:InvocationExecutionState.startable:end
) AND EXISTS (SELECT 1 FROM invocation_programs p JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE p.id=invocation_program_executions.program_id AND p.state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
) AND (r.status='running' OR (r.status='completed' AND r.invoked=1)) AND r.session_id=? AND r.tool_call_id=?)
