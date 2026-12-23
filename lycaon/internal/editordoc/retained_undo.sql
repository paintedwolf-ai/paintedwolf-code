SELECT revision,undo_bytes,undo_units FROM editor_document_changes WHERE document_id=? AND actor_kind IN (
  -- codegen:EditorActorKind.revertible:start
  'agent', 'restore'
  -- codegen:EditorActorKind.revertible:end
) ORDER BY revision DESC LIMIT 256
