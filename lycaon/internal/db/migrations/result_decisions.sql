-- What a coordinator asked to do with a worker's changes and what became of it.
-- A row is requested when its command ends and settled by the act itself.
CREATE TABLE IF NOT EXISTS result_decisions (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    relation TEXT NOT NULL CHECK (relation IN ('landings', 'rejections', 'shelvings')),
    result_id TEXT NOT NULL,
    request_json TEXT NOT NULL CHECK (json_valid(request_json)),
    tool_call_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN ('requested', 'landed', 'rejected', 'shelved', 'conflicts', 'refused', 'interrupted')),
    code TEXT NOT NULL DEFAULT '',
    conflicting_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(conflicting_paths_json)),
    report_json TEXT NOT NULL DEFAULT '' CHECK (report_json = '' OR json_valid(report_json)),
    requested_at TEXT NOT NULL,
    settled_at TEXT,
    CHECK ((outcome = 'requested') = (settled_at IS NULL))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_result_decisions_session ON result_decisions(session_id, relation, requested_at);
