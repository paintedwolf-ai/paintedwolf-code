DELETE FROM rewind_operations WHERE rowid IN (
  SELECT rowid FROM rewind_operations
  WHERE status IN (
    -- codegen:RewindStatus.purgeable:start
    'committed', 'rolled_back', 'diverged'
    -- codegen:RewindStatus.purgeable:end
  ) AND created_at < ?
  ORDER BY rowid LIMIT ?
)
