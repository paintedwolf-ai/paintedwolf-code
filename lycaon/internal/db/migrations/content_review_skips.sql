-- One file a person chose to leave out of the edit review settings.
CREATE TABLE content_review_skips (
    id TEXT PRIMARY KEY CHECK (id != ''),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- NULL for a file outside every attached folder; its path is absolute.
    root_id TEXT REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL CHECK (path != ''),
    -- NULL has no end.
    ends_at TEXT
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX idx_content_review_skips_file ON content_review_skips(project_id, COALESCE(root_id, ''), path);
CREATE INDEX idx_content_review_skips_root ON content_review_skips(root_id);
