CREATE TABLE IF NOT EXISTS command_completions (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK (handle != ''),
    occurrence_id TEXT NOT NULL CHECK (occurrence_id != ''),
    outcome TEXT NOT NULL CHECK (outcome != ''),
    code TEXT NOT NULL,
    digest TEXT NOT NULL,
    finished_at TEXT NOT NULL,
    published_at TEXT NOT NULL,
    observed INTEGER NOT NULL DEFAULT 0 CHECK (observed IN (0, 1)),
    PRIMARY KEY (session_id, handle)
) STRICT, WITHOUT ROWID;
