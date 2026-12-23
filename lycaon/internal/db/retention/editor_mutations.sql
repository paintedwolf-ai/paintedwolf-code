UPDATE editor_mutations SET response_json=NULL, content='', before_bytes=NULL,
    after_bytes=NULL, checkpoint=NULL, before_checkpoint=NULL, replay_compacted=1 WHERE rowid IN (
  SELECT rowid FROM editor_mutations
  WHERE replay_compacted=0 AND status IN (
    -- codegen:EditorMutationStatus.settled:start
    'complete', 'conflict', 'failed'
    -- codegen:EditorMutationStatus.settled:end
  ) AND created_at < ?
  ORDER BY rowid LIMIT ?
)
