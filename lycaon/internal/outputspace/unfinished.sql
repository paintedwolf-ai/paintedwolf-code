SELECT o.id, o.retained_bytes
FROM invocation_receipts i
JOIN invocation_programs p ON p.parent_receipt_id = i.id
JOIN invocation_program_outputs o ON o.program_id = p.id
WHERE i.session_id = ? AND o.state = 'releasing'
ORDER BY o.id
