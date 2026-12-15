-- Private durable screened outcomes keyed by invocation receipt.
-- Strictly separate from session_output_views; never materialized under @output/.
CREATE TABLE IF NOT EXISTS invocation_outcomes (
    receipt_id TEXT PRIMARY KEY REFERENCES invocation_receipts(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    assistant_message_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    view_name TEXT NOT NULL DEFAULT '',
    args_digest TEXT NOT NULL,
    held_handle TEXT NOT NULL DEFAULT '',
    held_state TEXT NOT NULL DEFAULT '' CHECK (held_state IN ('', 'pending', 'settled')),
    outcome TEXT NOT NULL CHECK (outcome IN ('completed', 'rejected', 'error')),
    blob_rel_path TEXT NOT NULL DEFAULT '',
    blob_sha256 TEXT NOT NULL DEFAULT '' CHECK (blob_sha256 = '' OR length(blob_sha256) = 64),
    retained_bytes INTEGER NOT NULL DEFAULT 0 CHECK (retained_bytes >= 0),
    facts_json TEXT NOT NULL DEFAULT '',
    attribution_json TEXT NOT NULL DEFAULT '',
    continuation_json TEXT NOT NULL DEFAULT '',
    export_status TEXT NOT NULL DEFAULT '' CHECK (export_status IN ('', 'succeeded', 'failed')),
    export_rel_path TEXT NOT NULL DEFAULT '',
    export_sha256 TEXT NOT NULL DEFAULT '' CHECK (export_sha256 = '' OR length(export_sha256) = 64),
    export_bytes INTEGER NOT NULL DEFAULT 0 CHECK (export_bytes >= 0),
    export_error_code TEXT NOT NULL DEFAULT '',
    export_meta_json TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (session_id, tool_call_id)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_invocation_outcomes_session
    ON invocation_outcomes(session_id, created_at, receipt_id);
CREATE INDEX IF NOT EXISTS idx_invocation_outcomes_project
    ON invocation_outcomes(project_id);
CREATE INDEX IF NOT EXISTS idx_invocation_outcomes_project_blob
    ON invocation_outcomes(project_id, blob_rel_path) WHERE blob_rel_path <> '';
CREATE INDEX IF NOT EXISTS idx_invocation_outcomes_held
    ON invocation_outcomes(session_id, held_handle) WHERE held_handle <> '';
