SELECT id, plan_json FROM source_mutations WHERE status NOT IN (
  -- codegen:SourceMutationStatus.in_flight:start
  'prepared', 'file_applied'
  -- codegen:SourceMutationStatus.in_flight:end
) AND json_extract(plan_json,'$.disposal')='discard' AND json_type(plan_json,'$.native_trash')='object' ORDER BY created_at ASC, id ASC
