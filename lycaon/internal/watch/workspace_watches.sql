 FROM watch_registrations WHERE state IN (
   -- codegen:WatchState.watching:start
   'live', 'enabled'
   -- codegen:WatchState.watching:end
 ) AND (conditions_json LIKE '%file_change%' OR conditions_json LIKE '%git_ref%')
