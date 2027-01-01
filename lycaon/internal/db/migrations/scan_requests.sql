-- One scan that a session asked for. The row is stored before the scan starts,
-- so that a start which the app did not finish is finished when it opens again.
CREATE TABLE scan_requests (
    id TEXT PRIMARY KEY CHECK (id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    categories_json TEXT NOT NULL CHECK (json_valid(categories_json)),
    -- Null for a request that named no paths.
    paths_json TEXT CHECK (paths_json IS NULL OR json_valid(paths_json)),
    -- The folders, files and scanners that were approved.
    start_json TEXT NOT NULL CHECK (json_valid(start_json)),
    state TEXT NOT NULL DEFAULT 'requested' CHECK (state IN (
        -- values:internal/scan/requests.State
        'requested', 'started', 'failed'
    )),
    pass_id TEXT NOT NULL DEFAULT '',
    scan_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(scan_ids_json)),
    -- Why the project's scanner selection could not be read and its last known one ran.
    selection_fault TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    CHECK ((state = 'failed') = (error != '')),
    CHECK (state != 'started' OR pass_id != '' OR scan_ids_json != '[]'),
    CHECK (state != 'requested' OR (pass_id = '' AND scan_ids_json = '[]'))
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_scan_requests_session ON scan_requests(session_id, created_at);
CREATE INDEX idx_scan_requests_unstarted ON scan_requests(id) WHERE state = 'requested';
