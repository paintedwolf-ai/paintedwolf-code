DELETE FROM source_mutations WHERE rowid IN (
  -- A started discard keeps its moving record until the copy is reclaimed
  -- or put back. Cleanup can therefore settle a failed restore whose
  -- receipt is valid and whose move is gone.
  -- Both keys are global. Keep the history link too so a damaged
  -- recovery key on an unfinished restore cannot release its evidence.
  WITH outstanding_moves AS MATERIALIZED (
    SELECT id, COALESCE(NULLIF(json_extract(plan_json, '$.history_entry_id'), ''), id) AS history_id
    FROM source_mutations
    WHERE kind='delete' AND CASE WHEN json_valid(plan_json) THEN
      COALESCE(json_extract(plan_json, '$.disposal'), '')='discard'
      AND COALESCE(json_extract(plan_json, '$.delete_started'), 0)=1
      AND json_type(plan_json, '$.native_trash') IS NOT NULL
      AND COALESCE(json_extract(plan_json, '$.native_trash.reclaimed'), 0)<>1
      AND COALESCE(json_extract(plan_json, '$.native_trash.put_back'), 0)<>1
    ELSE 0 END
  )
  SELECT rowid FROM source_mutations
  WHERE status IN (
    -- codegen:SourceMutationStatus.purgeable:start
    'committed', 'failed', 'diverged'
    -- codegen:SourceMutationStatus.purgeable:end
  ) AND created_at < ?
    AND id NOT IN (SELECT id FROM outstanding_moves)
    AND CASE
      WHEN NOT json_valid(plan_json) THEN 0
      WHEN status<>'committed' AND COALESCE(json_extract(plan_json, '$.hold_started'),0)<>0 THEN 0
      WHEN kind='restore' AND status<>'committed' AND json_extract(plan_json, '$.effect_started')=1 THEN
        COALESCE(json_extract(plan_json, '$.native_trash.recovery_key'), '') NOT IN (SELECT id FROM outstanding_moves)
        AND COALESCE(json_extract(plan_json, '$.history_entry_id'), '') NOT IN (SELECT history_id FROM outstanding_moves)
      ELSE 1
    END
    AND NOT EXISTS (SELECT 1 FROM source_file_requests r WHERE r.id=source_mutations.id AND r.state IN (
      -- codegen:SourceFileRequestState.recoverable:start
      'queued', 'running', 'failed', 'interrupted'
      -- codegen:SourceFileRequestState.recoverable:end
    ))
  ORDER BY rowid LIMIT ?
)
