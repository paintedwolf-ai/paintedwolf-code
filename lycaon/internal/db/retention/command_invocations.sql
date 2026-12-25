DELETE FROM command_invocations WHERE rowid IN (
  SELECT rowid FROM command_invocations WHERE created_at < ? ORDER BY rowid LIMIT ?
)
