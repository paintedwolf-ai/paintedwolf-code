UPDATE watch_registrations SET state=?,state_reason=?,revision=revision+1,updated_at=? WHERE watch_id=? AND project_id=? AND owner_kind='person' AND owner_person_id=? AND revision=? AND state IN (
  -- codegen:WatchState.open:start
  'enabled', 'paused'
  -- codegen:WatchState.open:end
)
