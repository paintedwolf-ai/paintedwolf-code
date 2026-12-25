SELECT revision FROM watch_registrations WHERE watch_id=? AND project_id=? AND owner_kind='person' AND owner_person_id=? AND state IN (
  -- codegen:WatchState.open:start
  'enabled', 'paused'
  -- codegen:WatchState.open:end
)
