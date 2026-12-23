DELETE FROM worker_operations WHERE rowid IN (
  SELECT rowid FROM worker_operations WHERE created_at < ? ORDER BY rowid LIMIT ?
)
