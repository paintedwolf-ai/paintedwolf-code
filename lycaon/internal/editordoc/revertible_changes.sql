SELECT h.revision,h.epoch,h.operation_id,h.actor_kind,COALESCE(h.person_id,''),h.client_id,COALESCE(h.reverted_by,''),h.created_at,
 COALESCE(c.session_id,''),COALESCE(s.title,''),COALESCE(c.turn,0)
 FROM editor_document_changes h
 LEFT JOIN source_text_contributions c ON c.document_id=h.document_id AND c.epoch=h.epoch AND c.operation_id=h.operation_id
 LEFT JOIN sessions s ON s.id=c.session_id
 WHERE h.document_id=? AND h.actor_kind IN (
   -- codegen:EditorActorKind.revertible:start
   'agent', 'restore'
   -- codegen:EditorActorKind.revertible:end
 ) AND (?=0 OR h.revision<?) ORDER BY h.revision DESC LIMIT ?
