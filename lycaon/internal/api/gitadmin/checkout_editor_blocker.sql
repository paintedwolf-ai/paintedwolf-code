
			SELECT document_id, root_id, path, status
			FROM editor_mutations
			WHERE project_id = ? AND branch_id = ? AND status IN (
			  -- codegen:EditorMutationStatus.holds_document:start
			  'prepared', 'file_applied', 'conflict'
			  -- codegen:EditorMutationStatus.holds_document:end
			)
			ORDER BY created_at ASC LIMIT 1
