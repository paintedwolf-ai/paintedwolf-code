SELECT
 EXISTS(SELECT 1 FROM source_history_entries WHERE project_id=?1 AND json_extract(undo_plan_json,'$.recovery_id')=?2)
 OR EXISTS(SELECT 1 FROM source_history_entries WHERE project_id=?1 AND json_extract(redo_plan_json,'$.recovery_id')=?2)
 OR EXISTS(SELECT 1 FROM source_mutations WHERE project_id=?1 AND status IN (
   -- codegen:SourceMutationStatus.recovery_claim:start
   'prepared', 'file_applied', 'failed', 'diverged'
   -- codegen:SourceMutationStatus.recovery_claim:end
 ) AND json_extract(NULLIF(plan_json,''),'$.recovery_id')=?2)
 OR EXISTS(SELECT 1 FROM source_mutations WHERE project_id=?1 AND id=?2 AND status IN (
   -- codegen:SourceMutationStatus.in_flight:start
   'prepared', 'file_applied'
   -- codegen:SourceMutationStatus.in_flight:end
 ))
