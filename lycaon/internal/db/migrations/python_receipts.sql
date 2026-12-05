CREATE TABLE IF NOT EXISTS python_receipts (
    execution_id TEXT PRIMARY KEY CHECK (execution_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    actor TEXT NOT NULL DEFAULT '',
    view TEXT NOT NULL DEFAULT '',
    checkout_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    revision TEXT NOT NULL CHECK (length(revision) = 64),
    started_at TEXT NOT NULL,
    completed_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_python_receipts_session_id ON python_receipts(session_id);
