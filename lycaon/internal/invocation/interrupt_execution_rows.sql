 FROM invocation_programs p WHERE p.id=program_id),''),settled_at=? WHERE state IN (
   -- codegen:InvocationExecutionState.active:start
   'prepared', 'waiting', 'running'
   -- codegen:InvocationExecutionState.active:end
 ) AND program_id IN (SELECT p.id FROM invocation_programs p JOIN invocation_receipts r ON r.id=p.parent_receipt_id WHERE (?='' OR r.session_id=?))
