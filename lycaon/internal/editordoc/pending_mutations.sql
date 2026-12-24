 FROM editor_mutations WHERE status IN (
   -- codegen:EditorMutationStatus.in_flight:start
   'prepared', 'file_applied'
   -- codegen:EditorMutationStatus.in_flight:end
 ) AND (?='' OR document_id=?) ORDER BY created_at, id
