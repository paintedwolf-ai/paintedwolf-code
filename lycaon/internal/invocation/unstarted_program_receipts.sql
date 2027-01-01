UPDATE invocation_receipts SET invoked=0
WHERE status='running' AND invoked IS NULL AND (?='' OR session_id=?)
  AND EXISTS (SELECT 1 FROM invocation_programs p WHERE p.parent_receipt_id=invocation_receipts.id)
  AND NOT EXISTS (SELECT 1 FROM invocation_programs p JOIN invocation_program_executions e ON e.program_id=p.id
    WHERE p.parent_receipt_id=invocation_receipts.id AND (e.owner_started=1 OR e.owner_invoked=1))
  AND NOT EXISTS (SELECT 1 FROM invocation_programs p JOIN invocation_program_progress g ON g.program_id=p.id
    WHERE p.parent_receipt_id=invocation_receipts.id)
