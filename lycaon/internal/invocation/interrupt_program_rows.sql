,settled_at=? WHERE state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
) AND parent_receipt_id IN (SELECT id FROM invocation_receipts WHERE (?='' OR session_id=?))
