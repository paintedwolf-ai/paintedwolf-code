SELECT EXISTS(SELECT 1 FROM editor_mutations WHERE project_id=? AND branch_id=? AND root_id=? AND path=? AND status IN (
  -- codegen:EditorMutationStatus.in_flight:start
  'prepared', 'file_applied'
  -- codegen:EditorMutationStatus.in_flight:end
))
