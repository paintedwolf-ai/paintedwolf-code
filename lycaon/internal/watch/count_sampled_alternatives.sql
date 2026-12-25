SELECT COUNT(*) FROM (
    SELECT 1 FROM watch_registrations wr JOIN json_each(wr.conditions_json) c
    WHERE wr.state IN (
      -- codegen:WatchState.watching:start
      'live', 'enabled'
      -- codegen:WatchState.watching:end
    ) AND json_extract(c.value,'$.kind') IN
        ('git_ref','file_change','http_ready','port_ready') LIMIT ?
)
