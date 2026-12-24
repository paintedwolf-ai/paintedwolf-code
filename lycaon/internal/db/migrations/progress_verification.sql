ALTER TABLE session_progress ADD COLUMN next_check_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_check_seq >= 1);

CREATE TABLE IF NOT EXISTS session_progress_checks (
    session_id TEXT NOT NULL REFERENCES session_progress(session_id) ON DELETE CASCADE,
    check_id INTEGER NOT NULL CHECK (check_id >= 1),
    item_id TEXT NOT NULL,
    -- The next number to give out when the check was applied. A check numbered
    -- below it was written without knowing this one.
    applied_seq INTEGER NOT NULL CHECK (applied_seq > check_id),
    record_json TEXT NOT NULL CHECK (json_valid(record_json)),
    PRIMARY KEY (session_id, check_id)
) STRICT, WITHOUT ROWID;
