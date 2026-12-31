ALTER TABLE call_reservations RENAME TO unqualified_reservations;
DROP INDEX idx_call_reservations_session;
CREATE TABLE IF NOT EXISTS call_reservations (
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    agent TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (root_id, path, agent)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_call_reservations_session ON call_reservations(session_id);
