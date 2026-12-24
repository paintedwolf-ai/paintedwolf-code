SELECT r.id, r.source_operation_id FROM editor_retargets r JOIN source_mutations m ON m.id=r.source_operation_id WHERE r.project_id=? AND r.branch_id=? AND r.root_id=? AND (?=r.from_path OR substr(?,1,length(r.from_path)+1)=r.from_path||'/') AND (m.status IN (
  -- codegen:SourceMutationStatus.holds_retarget:start
  'prepared', 'file_applied', 'committed'
  -- codegen:SourceMutationStatus.holds_retarget:end
) OR COALESCE(json_extract(m.plan_json,'$.hold_started'),0)=1) ORDER BY r.created_at, r.id LIMIT 1
