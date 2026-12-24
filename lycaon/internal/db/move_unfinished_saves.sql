UPDATE editor_mutations SET (branch_id, root_id, path, file_id)=(SELECT branch_id, root_id, path, file_id FROM editor_documents WHERE id=document_id)
WHERE document_id=? AND status IN (
  -- codegen:EditorMutationStatus.in_flight:start
  'prepared', 'file_applied'
  -- codegen:EditorMutationStatus.in_flight:end
)
