CREATE TABLE IF NOT EXISTS queue_holds (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    paused INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
    arranging INTEGER NOT NULL DEFAULT 0 CHECK (arranging IN (0, 1)),
    CHECK (paused = 1 OR arranging = 1)
) STRICT, WITHOUT ROWID;
