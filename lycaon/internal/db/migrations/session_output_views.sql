CREATE TABLE IF NOT EXISTS session_output_views (
    host_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    occurrence_key TEXT NOT NULL,
    tool_name TEXT NOT NULL DEFAULT '',
    tool_call_id TEXT NOT NULL DEFAULT '',
    rel_path TEXT NOT NULL,
    blob_rel_path TEXT NOT NULL,
    blob_sha256 TEXT NOT NULL CHECK (length(blob_sha256) = 64),
    representation TEXT NOT NULL CHECK (representation IN (
        -- values:internal/outputviews.Representation
        'json', 'text'
    )),
    complete INTEGER NOT NULL CHECK (complete IN (0,1)),
    retained_bytes INTEGER NOT NULL CHECK (retained_bytes >= 0),
    original_bytes INTEGER NOT NULL CHECK (original_bytes >= 0),
    origin TEXT NOT NULL DEFAULT '',
    placement TEXT NOT NULL CHECK (placement IN (
        -- values:internal/outputviews.Placement
        'made_way', 'pending', 'present'
    )),
    placed_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (session_id, occurrence_key),
    UNIQUE (session_id, rel_path)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_session_output_views_session ON session_output_views(session_id, host_id);
CREATE INDEX IF NOT EXISTS idx_session_output_views_project_blob ON session_output_views(project_id, blob_rel_path);
CREATE INDEX IF NOT EXISTS idx_session_output_views_pending ON session_output_views(host_id) WHERE placement = 'pending';
CREATE INDEX IF NOT EXISTS idx_session_output_views_present ON session_output_views(session_id, placed_at, host_id) WHERE placement = 'present';
