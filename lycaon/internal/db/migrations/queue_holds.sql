CREATE TABLE IF NOT EXISTS queue_holds (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    held_by TEXT NOT NULL CHECK (held_by IN (
        -- values:internal/queue.Holder
        'person', 'stop'
    ))
) STRICT, WITHOUT ROWID;
