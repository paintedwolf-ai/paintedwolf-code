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
    -- The tool call that ran the program, or empty.
    tool_call_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN (
        -- values:internal/portablepython.DatabaseOutcome
        'decided', 'published', 'incomplete', 'refused', 'discarded'
    )),
    record_json TEXT NOT NULL CHECK (json_valid(record_json))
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
    failure_json TEXT CHECK (failure_json IS NULL OR json_valid(failure_json)),
    finished INTEGER NOT NULL DEFAULT 0 CHECK (finished IN (0, 1)),
    CHECK (finished = 0 OR (content IS NULL AND (published_json IS NOT NULL OR failure_json IS NOT NULL))),
    UNIQUE (execution_id, position)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_python_settlements_call ON python_settlements(session_id, tool_call_id);
CREATE INDEX IF NOT EXISTS idx_python_settlements_decided ON python_settlements(outcome) WHERE outcome = 'decided';
