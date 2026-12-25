CREATE TABLE IF NOT EXISTS pending_compaction_enrichments (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    source_generation INTEGER NOT NULL CHECK (source_generation >= 0),
    episode_id TEXT NOT NULL CHECK (episode_id != ''),
    chunk_revision INTEGER NOT NULL CHECK (chunk_revision >= 0),
    covered_through_ord INTEGER NOT NULL CHECK (covered_through_ord >= 0),
    covered_through_message_id TEXT REFERENCES messages(id) ON DELETE CASCADE,
    source_seq INTEGER NOT NULL CHECK (source_seq >= 0),
    view_json TEXT NOT NULL CHECK (view_json != '' AND json_valid(view_json)),
    tokens_before INTEGER NOT NULL DEFAULT 0,
    tokens_after INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    CHECK (
        (covered_through_ord = 0 AND covered_through_message_id IS NULL) OR
        (covered_through_ord > 0 AND covered_through_message_id IS NOT NULL)
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_pending_compaction_enrichments_covered_message
    ON pending_compaction_enrichments(covered_through_message_id);

CREATE TABLE IF NOT EXISTS pending_compaction_spill_refs (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    PRIMARY KEY (session_id, rel_path)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_pending_compaction_spill_refs_project_path
    ON pending_compaction_spill_refs(project_id, rel_path);
