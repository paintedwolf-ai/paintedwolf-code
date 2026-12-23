
		SELECT o.id, o.program_id, COALESCE(o.execution_id,''), o.stream, o.reference, o.blob_json
		FROM invocation_program_outputs o
		JOIN invocation_programs p ON p.id=o.program_id
		JOIN invocation_receipts i ON i.id=p.parent_receipt_id
		WHERE i.session_id=? AND o.id>? AND o.stream IN (
		  -- codegen:InvocationOutputStream.process:start
		  'stdout', 'stderr'
		  -- codegen:InvocationOutputStream.process:end
		)
