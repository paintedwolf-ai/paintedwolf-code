UPDATE watch_registrations SET cursors_json = json_set(cursors_json, ?, ?), updated_at = ? WHERE watch_id = ? AND state IN (
  -- codegen:WatchState.watching:start
  'live', 'enabled'
  -- codegen:WatchState.watching:end
)
