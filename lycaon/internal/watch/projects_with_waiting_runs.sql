SELECT p.id FROM projects p WHERE EXISTS (
  SELECT 1 FROM watch_runs r WHERE r.project_id = p.id AND r.reserved_at IS NULL AND r.status IN (
    -- codegen:WatchRunStatus.not_started:start
    'pending', 'queued'
    -- codegen:WatchRunStatus.not_started:end
  )
)
