SELECT COALESCE(SUM(o.retained_bytes), 0)
FROM invocation_receipts i
JOIN invocation_programs p ON p.parent_receipt_id = i.id
JOIN invocation_program_outputs o ON o.program_id = p.id
WHERE i.session_id = ?
