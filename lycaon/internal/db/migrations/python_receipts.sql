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

CREATE TABLE IF NOT EXISTS python_settlements (
    execution_id TEXT NOT NULL PRIMARY KEY CHECK (execution_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    outcome TEXT NOT NULL CHECK (outcome != ''),
    decision_json TEXT NOT NULL CHECK (json_valid(decision_json))
) STRICT;

CREATE TABLE IF NOT EXISTS python_settlement_steps (
    id INTEGER PRIMARY KEY,
    execution_id TEXT NOT NULL REFERENCES python_settlements(execution_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK (position >= 0),
    change_json TEXT NOT NULL CHECK (json_valid(change_json)),
    content BLOB,
    operations_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(operations_json)),
    expected_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(expected_json)),
    published_json TEXT CHECK (published_json IS NULL OR json_valid(published_json)),
    finished INTEGER NOT NULL DEFAULT 0 CHECK (finished IN (0, 1)),
    CHECK (finished = 0 OR (content IS NULL AND published_json IS NOT NULL)),
    UNIQUE (execution_id, position)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_python_settlements_session_id ON python_settlements(session_id, outcome);
