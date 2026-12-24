UPDATE editor_mutations SET response_json=NULL, content='', before_bytes=NULL,
    after_bytes=NULL, checkpoint=NULL, before_checkpoint=NULL, replay_compacted=1 WHERE rowid IN (
  SELECT rowid FROM editor_mutations
  WHERE replay_compacted=0 AND status IN (
    -- codegen:EditorMutationStatus.settled:start
    'complete', 'conflict', 'failed'
    -- codegen:EditorMutationStatus.settled:end
  ) AND created_at < ?
  -- The newest completed save still names the revision it ended at.
  AND rowid NOT IN (
    SELECT save FROM (
      SELECT rowid AS save, ROW_NUMBER() OVER (PARTITION BY document_id ORDER BY draft_revision DESC, created_at DESC, id DESC) AS place
      FROM editor_mutations WHERE replay_compacted=0 AND status = 'complete'
    ) WHERE place = 1
  )
  ORDER BY rowid LIMIT ?
)
