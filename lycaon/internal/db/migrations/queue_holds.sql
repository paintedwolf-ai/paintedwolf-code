CREATE TABLE IF NOT EXISTS queue_holds (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    holder TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, holder)
) STRICT, WITHOUT ROWID;
