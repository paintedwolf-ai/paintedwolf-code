CREATE TABLE IF NOT EXISTS mid_turn_note_repairs (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    carrier_id TEXT NOT NULL CHECK (carrier_id != ''),
    draft_revision INTEGER NOT NULL CHECK (draft_revision >= 1),
    intent_id TEXT NOT NULL DEFAULT '',
    token TEXT NOT NULL CHECK (token != ''),
    surface_id TEXT NOT NULL DEFAULT '',
    screened_draft_ref TEXT NOT NULL DEFAULT '',
    screened_draft_text TEXT NOT NULL DEFAULT '',
    evidence_boundary_json TEXT NOT NULL CHECK (json_valid(evidence_boundary_json)),
    status TEXT NOT NULL CHECK (status IN ('pending', 'published', 'exhausted', 'retired')),
    published_note_id TEXT NOT NULL DEFAULT '',
    published_content_sha256 TEXT NOT NULL DEFAULT '',
    accepted_body_sha256 TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (session_id, carrier_id, draft_revision)
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX IF NOT EXISTS idx_mid_turn_note_repairs_session_token
    ON mid_turn_note_repairs(session_id, token);

CREATE UNIQUE INDEX IF NOT EXISTS idx_mid_turn_note_repairs_pending
    ON mid_turn_note_repairs(session_id) WHERE status = 'pending';
