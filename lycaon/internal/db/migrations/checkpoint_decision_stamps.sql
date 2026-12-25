CREATE TABLE checkpoint_decision_stamps_new (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    checkpoint_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    decision_json TEXT NOT NULL CHECK (json_valid(decision_json)),
    after_result INTEGER NOT NULL CHECK (after_result IN (0, 1)),
    created_at TEXT NOT NULL,
    PRIMARY KEY (session_id, checkpoint_id)
) STRICT, WITHOUT ROWID;

INSERT INTO checkpoint_decision_stamps_new (session_id, checkpoint_id, tool_call_id, decision_json, after_result, created_at)
SELECT session_id, json_extract(decision_json, '$.checkpoint_id'), tool_call_id, decision_json, 0, created_at
FROM checkpoint_decision_stamps
WHERE decision_json != '';

DROP TABLE checkpoint_decision_stamps;
ALTER TABLE checkpoint_decision_stamps_new RENAME TO checkpoint_decision_stamps;
