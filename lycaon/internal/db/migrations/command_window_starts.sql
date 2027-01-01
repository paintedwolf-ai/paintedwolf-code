-- A command names the file list it began from, not each content in it.
DROP TABLE source_command_window_objects;
CREATE TABLE source_command_window_starts (
    window_id TEXT NOT NULL REFERENCES source_command_windows(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    snapshot_id TEXT REFERENCES source_snapshots(id),
    exact_file INTEGER NOT NULL DEFAULT 0 CHECK (exact_file IN (0, 1)),
    file_sha256 TEXT NOT NULL DEFAULT '',
    file_size INTEGER NOT NULL DEFAULT 0 CHECK (file_size >= 0),
    session_scratch TEXT NOT NULL DEFAULT '',
    CHECK (exact_file = 0 OR snapshot_id IS NULL),
    CHECK (exact_file = 1 OR (file_sha256 = '' AND file_size = 0)),
    PRIMARY KEY (window_id, path)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_source_command_window_starts_snapshot
    ON source_command_window_starts(snapshot_id) WHERE snapshot_id IS NOT NULL;
