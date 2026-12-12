CREATE TABLE session_entries_rebuild (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ord INTEGER NOT NULL CHECK (ord > 0),
    created_at TEXT NOT NULL,
    UNIQUE (session_id, ord)
) STRICT;

INSERT INTO session_entries_rebuild (id, session_id, ord, created_at)
SELECT id, session_id, ord, created_at FROM session_entries;
