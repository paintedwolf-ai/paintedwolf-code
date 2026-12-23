SELECT id FROM source_mutations WHERE status IN (
  -- codegen:SourceMutationStatus.in_flight:start
  'prepared', 'file_applied'
  -- codegen:SourceMutationStatus.in_flight:end
) ORDER BY created_at,id
