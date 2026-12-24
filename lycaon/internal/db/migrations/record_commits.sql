-- One row for each SQL commit that asked the host to change session records.
CREATE TABLE IF NOT EXISTS record_commits (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    position INTEGER NOT NULL CHECK (position > 0),
    tool_call_id TEXT NOT NULL CHECK (tool_call_id != ''),
    principal TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- values:internal/recordcommits.State
        'prepared', 'committed', 'settled'
    )),
    set_aside TEXT NOT NULL DEFAULT '' CHECK (set_aside IN ('',
        -- values:internal/recordcommits.SetAside
        'root_unavailable', 'root_replaced', 'apply_unavailable', 'requests_unreadable'
    )),
    commit_requests TEXT CHECK (commit_requests IS NULL OR json_valid(commit_requests)),
    end_requests TEXT CHECK (end_requests IS NULL OR json_valid(end_requests)),
    commit_outcome TEXT CHECK (commit_outcome IS NULL OR json_valid(commit_outcome)),
    end_outcome TEXT CHECK (end_outcome IS NULL OR json_valid(end_outcome)),
    root_id TEXT NOT NULL DEFAULT '',
    root_generation INTEGER NOT NULL DEFAULT 0 CHECK (root_generation >= 0),
    holder TEXT NOT NULL CHECK (holder != ''),
    fence INTEGER NOT NULL CHECK (fence > 0),
    created_at TEXT NOT NULL,
    settled_at TEXT NOT NULL DEFAULT '',
    stopped_at TEXT NOT NULL DEFAULT '',
    approval_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, operation_id, position),
    CHECK (commit_requests IS NOT NULL OR end_requests IS NOT NULL),
    CHECK ((root_id = '') = (root_generation = 0)),
    CHECK (commit_requests IS NOT NULL OR commit_outcome IS NULL),
    CHECK (end_requests IS NOT NULL OR end_outcome IS NULL),
    CHECK (CASE state
        WHEN 'prepared' THEN root_id != '' AND commit_outcome IS NULL AND end_outcome IS NULL AND settled_at = ''
        WHEN 'committed' THEN (commit_requests IS NULL OR commit_outcome IS NOT NULL) AND end_requests IS NOT NULL AND end_outcome IS NULL AND settled_at = ''
        ELSE (commit_requests IS NULL OR commit_outcome IS NOT NULL) AND (end_requests IS NULL OR end_outcome IS NOT NULL) AND set_aside = '' AND settled_at != ''
    END)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_record_commits_unsettled ON record_commits(session_id) WHERE state != 'settled';
CREATE INDEX IF NOT EXISTS idx_record_commits_call ON record_commits(session_id, tool_call_id);
