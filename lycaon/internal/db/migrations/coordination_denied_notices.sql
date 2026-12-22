CREATE TABLE IF NOT EXISTS coordination_denied_notices (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    pending_rule_name TEXT NOT NULL DEFAULT '',
    pending_rule_scope TEXT NOT NULL DEFAULT '',
    delivered_key TEXT NOT NULL DEFAULT ''
) STRICT, WITHOUT ROWID;
