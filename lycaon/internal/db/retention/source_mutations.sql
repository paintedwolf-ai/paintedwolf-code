DELETE FROM source_mutations WHERE rowid IN (
  SELECT rowid FROM source_mutations
  WHERE status IN (
    -- codegen:SourceMutationStatus.purgeable:start
    'committed', 'failed', 'diverged'
    -- codegen:SourceMutationStatus.purgeable:end
  ) AND created_at < ?
    -- Only the move records whether its retained copy is settled.
    AND CASE WHEN json_valid(plan_json) THEN NOT (
      kind='delete'
      AND COALESCE(json_extract(plan_json, '$.disposal'), '')='discard'
      AND COALESCE(json_extract(plan_json, '$.delete_started'), 0)=1
      AND json_type(plan_json, '$.native_trash') IS NOT NULL
      AND COALESCE(json_extract(plan_json, '$.native_trash.reclaimed'), 0)<>1
      AND COALESCE(json_extract(plan_json, '$.native_trash.put_back'), 0)<>1
    ) AND (status='committed' OR COALESCE(json_extract(plan_json, '$.hold_started'),0)=0)
    ELSE 0 END
    AND NOT EXISTS (SELECT 1 FROM source_file_requests r WHERE r.id=source_mutations.id AND r.state IN (
      -- codegen:SourceFileRequestState.recoverable:start
      'queued', 'running', 'failed', 'interrupted'
      -- codegen:SourceFileRequestState.recoverable:end
    ))
  ORDER BY rowid LIMIT ?
)
