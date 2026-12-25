-- The open move of a plan file, stored before the file moves.
CREATE TABLE IF NOT EXISTS blueprint_moves (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    from_path TEXT NOT NULL,
    to_path TEXT NOT NULL,
    plan_id TEXT NOT NULL,
    file_entry TEXT NOT NULL,
    created_at TEXT NOT NULL,
    CHECK (from_path != to_path)
) STRICT, WITHOUT ROWID;
