UPDATE invocation_programs SET state='interrupted',status_code=NULL,stop_code='TOOL_OWNER_INTERRUPTED',detail_ref=?,settled_at=? WHERE id=? AND state IN (
  -- codegen:InvocationProgramState.active:start
  'running', 'waiting'
  -- codegen:InvocationProgramState.active:end
) AND parent_receipt_id IN (SELECT id FROM invocation_receipts WHERE session_id=?)
