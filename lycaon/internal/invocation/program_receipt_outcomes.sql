UPDATE invocation_receipts SET invoked = p.state IN (?1, ?2)
FROM invocation_programs p
WHERE p.parent_receipt_id = invocation_receipts.id
  AND invocation_receipts.status = 'running' AND invocation_receipts.invoked IS NULL
  AND (?3 = '' OR invocation_receipts.session_id = ?3)
  AND (p.state IN (?1, ?2) OR (
    NOT EXISTS (SELECT 1 FROM invocation_program_executions e WHERE e.program_id = p.id AND (e.owner_started = 1 OR e.owner_invoked = 1))
    AND NOT EXISTS (SELECT 1 FROM invocation_program_progress g WHERE g.program_id = p.id)))
