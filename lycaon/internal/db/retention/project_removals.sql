DELETE FROM project_removals WHERE rowid IN (
    SELECT rowid FROM project_removals WHERE settled = 1 AND created_at < ? ORDER BY rowid LIMIT ?
)
