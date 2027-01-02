-- Main SQLite schema.
-- Text timestamps are RFC 3339 UTC; numeric timestamps name their unit.

PRAGMA foreign_keys = ON;
PRAGMA auto_vacuum = INCREMENTAL;

-- === CORE TABLES ===

-- Humans who act on this host. The store seeds its one owner at creation;
-- durable authorship references these ids, never a window or tab.
CREATE TABLE IF NOT EXISTS people (
    id TEXT PRIMARY KEY,
    role TEXT NOT NULL CHECK (role IN (
        -- codegen:PersonRole:start
        'owner'
        -- codegen:PersonRole:end
    )),
    created_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX IF NOT EXISTS idx_people_one_owner
    ON people(role) WHERE role = 'owner';

CREATE TRIGGER IF NOT EXISTS people_identity_immutable
BEFORE UPDATE ON people
BEGIN
    SELECT RAISE(ABORT, 'people rows are immutable');
END;

CREATE TRIGGER IF NOT EXISTS people_owner_retained
BEFORE DELETE ON people
WHEN OLD.role = 'owner'
BEGIN
    SELECT RAISE(ABORT, 'the host owner cannot be removed');
END;

-- Chat-first project workspaces (nullable name, recency metadata).
CREATE TABLE IF NOT EXISTS projects (
    id TEXT PRIMARY KEY,
    name TEXT,
    last_opened_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    roots_generation INTEGER NOT NULL DEFAULT 0,
    source_history_ordinal INTEGER NOT NULL DEFAULT 0 CHECK (source_history_ordinal >= 0),
    session_count INTEGER NOT NULL DEFAULT 0 CHECK (session_count >= 0),
    last_session_activity_at TEXT,
    starred INTEGER NOT NULL DEFAULT 0,
    cover_artifact_id TEXT,
    cover_root_session_id TEXT,
    cover_source TEXT,
    cover_updated_at TEXT,
    -- JSON {trust_surface_id: bool}; missing keys default on.
    trust_enabled TEXT NOT NULL DEFAULT '{}'
        CHECK (json_valid(trust_enabled)),
    -- JSON surface stamps and read times; retained bytes live in project_trust_baselines.
    trust_read_baseline TEXT NOT NULL DEFAULT '{}'
        CHECK (json_valid(trust_read_baseline)),
    -- Density-pass progress marker. 'cold' means every content_blob_objects
    -- row for this project has already been recompressed; reads are identical
    -- either way. Reopening the project (last_opened_at advancing) resets it.
    storage_tier TEXT NOT NULL DEFAULT 'hot' CHECK (storage_tier IN (
        -- codegen:StorageTier:start
        'hot', 'cold'
        -- codegen:StorageTier:end
    )),
    source_history_epoch TEXT NOT NULL DEFAULT ''
) STRICT;

-- Retained configuration bytes are loaded only for Trust, never the project list.
CREATE TABLE IF NOT EXISTS project_trust_baselines (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    review_state TEXT NOT NULL CHECK (json_valid(review_state))
) STRICT, WITHOUT ROWID;

-- A project's source namespaces: attached folders, the draft workspace, and one
-- outside namespace whose paths are host paths beyond every folder.
CREATE TABLE IF NOT EXISTS project_roots (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    label TEXT NOT NULL CHECK (
        label = trim(label)
        AND length(label) BETWEEN 1 AND 64
        AND label NOT IN ('.', '..')
        AND substr(label, 1, 1) != '@'
        AND instr(label, char(0)) = 0
        AND instr(label, char(9)) = 0
        AND instr(label, char(10)) = 0
        AND instr(label, char(13)) = 0
        AND instr(label, '/') = 0
        AND instr(label, '\') = 0
    ),
    is_primary INTEGER NOT NULL DEFAULT 0,
    git_remote_hash TEXT,
    added_at TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'attached' CHECK (kind IN (
        -- values:internal/project.RootKind
        'attached', 'draft', 'outside'
    )),
    variable TEXT NOT NULL DEFAULT '',
    CHECK ((kind = 'outside') = (path = '')),
    CHECK (kind != 'outside' OR is_primary = 0),
    UNIQUE(project_id, path)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_project_roots_project_id ON project_roots(project_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_one_primary
    ON project_roots(project_id) WHERE is_primary = 1;
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_label
    ON project_roots(project_id, label COLLATE NOCASE) WHERE kind != 'outside';
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_variable
    ON project_roots(project_id, variable) WHERE kind != 'outside' AND variable != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_one_draft
    ON project_roots(project_id) WHERE kind = 'draft';

-- Restart-safe draft-to-folder transitions.
CREATE TABLE IF NOT EXISTS project_promotions (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    source_path TEXT NOT NULL,
    destination_path TEXT NOT NULL,
    stage_path TEXT NOT NULL,
    reservation_path TEXT NOT NULL,
    init_git INTEGER NOT NULL DEFAULT 0,
    phase TEXT NOT NULL CHECK (phase IN (
        -- values:internal/project.PromotionPhase
        'queued', 'staged', 'installed', 'committed'
    )),
    source_sha256 TEXT NOT NULL DEFAULT '',
    manifest_sha256 TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    destination_identity TEXT NOT NULL DEFAULT '',
    cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
    recovery_code TEXT NOT NULL DEFAULT '' CHECK (recovery_code IN ('',
        -- values:internal/project.PromotionRecoveryCode
        'draft_changed', 'destination_not_empty', 'cleanup_failed', 'step_failed'
    ))
) STRICT;

-- Revision-pinned file briefing cache rows.
CREATE TABLE IF NOT EXISTS file_briefings (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    target_key TEXT NOT NULL,
    attempt_id TEXT NOT NULL CHECK (length(attempt_id) = 36),
    presentation TEXT NOT NULL CHECK (presentation IN (
        -- codegen:BriefingPresentation:start
        'current', 'document', 'version'
        -- codegen:BriefingPresentation:end
    )),
    source_sha256 TEXT NOT NULL,
    trigger TEXT NOT NULL CHECK (trigger IN (
        -- codegen:BriefingTrigger.fired:start
        'automatic', 'manual'
        -- codegen:BriefingTrigger.fired:end
    )),
    status TEXT NOT NULL CHECK (status IN (
        -- values:internal/filebriefing.Status
        'preview', 'pending', 'complete', 'failed'
    )),
    preview_json TEXT NOT NULL CHECK (json_valid(preview_json)),
    locations_json TEXT NOT NULL CHECK (json_valid(locations_json)),
    sections_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(sections_json)),
    truncated INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
    error TEXT NOT NULL DEFAULT '',
    fallback_text TEXT NOT NULL DEFAULT '' CHECK (length(fallback_text) <= 8192),
    updated_at TEXT NOT NULL,
    last_accessed_at_ms INTEGER NOT NULL,
    storage_bytes INTEGER GENERATED ALWAYS AS (
        length(CAST(project_id AS BLOB)) + length(CAST(root_id AS BLOB)) +
        length(CAST(path AS BLOB)) + length(CAST(target_key AS BLOB)) +
        length(CAST(attempt_id AS BLOB)) +
        length(CAST(presentation AS BLOB)) + length(CAST(source_sha256 AS BLOB)) +
        length(CAST(trigger AS BLOB)) + length(CAST(status AS BLOB)) +
        length(CAST(preview_json AS BLOB)) + length(CAST(locations_json AS BLOB)) +
        length(CAST(sections_json AS BLOB)) + length(CAST(error AS BLOB)) +
        length(CAST(fallback_text AS BLOB)) + length(CAST(updated_at AS BLOB)) + 144
    ) STORED,
    record_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, root_id, path, target_key)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_file_briefings_root ON file_briefings(root_id);
CREATE INDEX IF NOT EXISTS idx_file_briefings_record ON file_briefings(project_id, record_id);

-- Briefing results are content-addressed by their input manifest; targets
-- point at immutable records built from those results.
CREATE TABLE IF NOT EXISTS briefing_epochs (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    cache_epoch INTEGER NOT NULL CHECK (cache_epoch > 0)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS briefing_manifests (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    manifest_hash TEXT NOT NULL CHECK (length(manifest_hash) = 64),
    profile_id TEXT NOT NULL,
    profile_version TEXT NOT NULL,
    section_id TEXT NOT NULL,
    template_id TEXT NOT NULL,
    template_version TEXT NOT NULL,
    content_blob_sha256 TEXT NOT NULL CHECK (length(content_blob_sha256) = 64),
    coverage_json TEXT NOT NULL CHECK (json_valid(coverage_json)),
    unavailable_inputs INTEGER NOT NULL DEFAULT 0 CHECK (unavailable_inputs >= 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, manifest_hash)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_briefing_manifests_content_blob
    ON briefing_manifests(project_id, content_blob_sha256);

CREATE TABLE IF NOT EXISTS briefing_results (
    project_id TEXT NOT NULL,
    manifest_hash TEXT NOT NULL,
    text TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN (
        -- codegen:BriefingSource:start
        'summarizer', 'fallback', 'deterministic'
        -- codegen:BriefingSource:end
    )),
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    quality_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(quality_json)),
    created_at TEXT NOT NULL,
    upgraded_at TEXT,
    PRIMARY KEY (project_id, manifest_hash),
    FOREIGN KEY (project_id, manifest_hash) REFERENCES briefing_manifests(project_id, manifest_hash) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS briefing_records (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    record_id TEXT NOT NULL CHECK (length(record_id) = 64),
    profile_id TEXT NOT NULL,
    profile_version TEXT NOT NULL,
    method TEXT NOT NULL CHECK (method IN (
        -- codegen:BriefingMethod:start
        'model', 'deterministic', 'mixed'
        -- codegen:BriefingMethod:end
    )),
    origin_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(origin_json)),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, record_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS briefing_record_sections (
    project_id TEXT NOT NULL,
    record_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    section_id TEXT NOT NULL,
    manifest_hash TEXT NOT NULL CHECK (length(manifest_hash) = 64),
    PRIMARY KEY (project_id, record_id, ordinal),
    FOREIGN KEY (project_id, record_id) REFERENCES briefing_records(project_id, record_id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_briefing_record_sections_manifest
    ON briefing_record_sections(project_id, manifest_hash);

CREATE TABLE IF NOT EXISTS briefing_targets (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    profile_id TEXT NOT NULL,
    target_key TEXT NOT NULL,
    target_kind TEXT NOT NULL CHECK (target_kind IN (
        -- values:internal/briefing.TargetKind
        'effect', 'command', 'git', 'outside', 'activity', 'worker'
    )),
    target_json TEXT NOT NULL CHECK (json_valid(target_json)),
    scope_fingerprint TEXT NOT NULL,
    sections_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(sections_json) AND json_type(sections_json) = 'array'),
    record_id TEXT,
    cache_epoch INTEGER NOT NULL CHECK (cache_epoch > 0),
    revision INTEGER NOT NULL CHECK (revision > 0),
    attempt_id TEXT NOT NULL DEFAULT '',
    attempt_trigger TEXT NOT NULL DEFAULT '' CHECK (attempt_trigger IN (
        -- codegen:BriefingTrigger:start
        '', 'automatic', 'manual'
        -- codegen:BriefingTrigger:end
    )),
    invocation_class TEXT NOT NULL DEFAULT '' CHECK (invocation_class IN (
        -- codegen:BriefingInvocationClass:start
        '', 'overlay', 'requested'
        -- codegen:BriefingInvocationClass:end
    )),
    attempt_status TEXT NOT NULL DEFAULT 'idle' CHECK (attempt_status IN (
        -- codegen:BriefingTargetAttemptStatus:start
        'idle', 'pending', 'complete', 'failed', 'cancelled'
        -- codegen:BriefingTargetAttemptStatus:end
    )),
    attempt_started_at TEXT,
    error_code TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    regenerate_outcome TEXT NOT NULL DEFAULT '' CHECK (regenerate_outcome IN ('',
        -- values:internal/briefing.RegenerateOutcome
        'inputs_unchanged', 'started'
    )),
    intent_text TEXT,
    intent_checkpoint_id TEXT,
    intent_action_id TEXT,
    intent_scope TEXT,
    outcome_json TEXT NOT NULL DEFAULT '{"state":"unknown"}' CHECK (json_valid(outcome_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK ((intent_text IS NULL) = (intent_checkpoint_id IS NULL) AND (intent_text IS NULL) = (intent_action_id IS NULL) AND (intent_text IS NULL) = (intent_scope IS NULL)),
    PRIMARY KEY (project_id, profile_id, target_key)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_briefing_targets_updated
    ON briefing_targets(project_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_briefing_targets_record
    ON briefing_targets(project_id, record_id);
CREATE INDEX IF NOT EXISTS idx_briefing_targets_status
    ON briefing_targets(project_id, attempt_status);

CREATE TABLE IF NOT EXISTS briefing_checkpoint_pins (
    checkpoint_id TEXT NOT NULL REFERENCES checkpoints(id) ON DELETE CASCADE,
    manifest_hash TEXT NOT NULL,
    project_id TEXT NOT NULL,
    record_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (checkpoint_id, manifest_hash)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_briefing_checkpoint_pins_manifest
    ON briefing_checkpoint_pins(project_id, manifest_hash);
CREATE INDEX IF NOT EXISTS idx_briefing_checkpoint_pins_record
    ON briefing_checkpoint_pins(project_id, record_id);

CREATE TRIGGER IF NOT EXISTS queue_deleted_briefing_manifest_content_blob
AFTER DELETE ON briefing_manifests
BEGIN
    INSERT OR IGNORE INTO content_blob_reclaim_queue (project_id, sha256)
    SELECT OLD.project_id, OLD.content_blob_sha256
    WHERE NOT EXISTS (
        SELECT 1 FROM model_outputs
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    ) AND NOT EXISTS (
        SELECT 1 FROM evidence_records
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    ) AND NOT EXISTS (
        SELECT 1 FROM briefing_manifests
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    );
END;
CREATE INDEX IF NOT EXISTS idx_file_briefings_file_lru
ON file_briefings(project_id, root_id, path, last_accessed_at_ms, target_key);
CREATE INDEX IF NOT EXISTS idx_file_briefings_project_lru
ON file_briefings(project_id, last_accessed_at_ms, root_id, path, target_key);
CREATE INDEX IF NOT EXISTS idx_file_briefings_lru
ON file_briefings(last_accessed_at_ms, project_id, root_id, path, target_key);

-- Editor drafts belong to logical files. Path is the current address and
-- may change while the document and its version dropdown stay attached. The
-- root's folder is resolved live from project_roots, since a root keeps its id
-- when its folder moves.
-- held_agent_version_id names the retained state of an agent edit this draft
-- carries and disk does not.
CREATE TABLE IF NOT EXISTS editor_documents (
    branch_id TEXT NOT NULL,
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    draft TEXT NOT NULL,
    base_content TEXT NOT NULL,
    base_sha256 TEXT NOT NULL,
    encoding TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    eol TEXT NOT NULL CHECK (eol IN (
        -- values:internal/editorconfig.EndOfLine
        'lf', 'crlf'
    )),
    base_eol TEXT NOT NULL CHECK (base_eol IN (
        -- values:internal/editorconfig.EndOfLine
        'lf', 'crlf'
    )),
    mixed_eol INTEGER NOT NULL DEFAULT 0,
    base_mixed_eol INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0),
    dirty INTEGER NOT NULL DEFAULT 0 CHECK (dirty IN (0, 1)),
    diverged INTEGER NOT NULL DEFAULT 0 CHECK (diverged IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    -- When a person or agent last opened the document. Read retention keeps
    -- the most recently opened; writes and disk reconciliation do not count.
    opened_at TEXT NOT NULL,
    held_agent_version_id TEXT NOT NULL DEFAULT '',
    -- The path has no file on disk; the draft and saved base stay.
    absent INTEGER NOT NULL DEFAULT 0 CHECK (absent IN (0, 1)),
    outside_parent_binding TEXT NOT NULL DEFAULT '',
    -- The file system entry the document was last read from or saved to. It
    -- finds the file again when a program outside the application moves it.
    entry_identity TEXT NOT NULL DEFAULT '',
    -- One document per branch path; file_id rebinds when the path is recreated.
    UNIQUE(project_id, branch_id, root_id, path)
) STRICT;

-- A checkpoint retains CRDT identities and tombstones. Updates after its head
-- replay into it; transport receipts survive checkpoint compaction.
CREATE TABLE IF NOT EXISTS editor_replica_heads (
    document_id TEXT PRIMARY KEY REFERENCES editor_documents(id) ON DELETE CASCADE,
    epoch INTEGER NOT NULL DEFAULT 1 CHECK (epoch > 0),
    host_client INTEGER NOT NULL CHECK (host_client BETWEEN 1 AND 4294967295),
    filesystem_client INTEGER NOT NULL CHECK (filesystem_client BETWEEN 1 AND 4294967295 AND filesystem_client <> host_client),
    published_checkpoint BLOB NOT NULL,
    checkpoint BLOB NOT NULL,
    checkpoint_revision INTEGER NOT NULL CHECK (checkpoint_revision > 0),
    vector BLOB NOT NULL,
    published_revision INTEGER NOT NULL CHECK (published_revision > 0)
) STRICT;

-- Authorship is a source fact even before a shared document reaches disk.
CREATE TABLE IF NOT EXISTS source_text_contributions (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    document_id TEXT NOT NULL,
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    revision INTEGER NOT NULL CHECK (revision > 0),
    operation_id TEXT NOT NULL,
    origin TEXT NOT NULL CHECK (origin IN (
        -- values:pkg/api.SourceChangeOrigin
        'user', 'agent', 'external'
    )),
    -- The person who authored user text, and the client they typed it in.
    person_id TEXT REFERENCES people(id),
    client_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL,
    turn INTEGER NOT NULL CHECK (turn >= 0),
    tool_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    job_id TEXT NOT NULL DEFAULT '',
    inserted_json TEXT NOT NULL CHECK (json_valid(inserted_json)),
    deleted_json TEXT NOT NULL CHECK (json_valid(deleted_json)),
    created_at TEXT NOT NULL,
    CHECK ((origin = 'user') = (person_id IS NOT NULL)),
    UNIQUE (document_id, epoch, operation_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_source_text_contributions_file
    ON source_text_contributions(file_id);
CREATE INDEX IF NOT EXISTS idx_source_text_contributions_person
    ON source_text_contributions(person_id) WHERE person_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_source_text_contributions_document
    ON source_text_contributions(document_id, epoch, revision);
CREATE INDEX IF NOT EXISTS idx_source_text_contributions_session
    ON source_text_contributions(project_id, session_id, turn, file_id);

-- Indexed character ranges select relevant authors without decoding a document's history.
CREATE TABLE IF NOT EXISTS source_text_identity_ranges (
    contribution_id TEXT NOT NULL REFERENCES source_text_contributions(id) ON DELETE CASCADE,
    document_id TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN (
        -- codegen:SourceTextIdentityKind:start
        'inserted', 'deleted'
        -- codegen:SourceTextIdentityKind:end
    )),
    client INTEGER NOT NULL,
    clock_start INTEGER NOT NULL,
    clock_end INTEGER NOT NULL CHECK (clock_end > clock_start),
    PRIMARY KEY (contribution_id,kind,client,clock_start,clock_end)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_text_identity_ranges_lookup
    ON source_text_identity_ranges(document_id,epoch,client,clock_end,clock_start);

CREATE TABLE IF NOT EXISTS source_version_text_states (
    revision INTEGER NOT NULL CHECK (revision >= 0),
    version_id TEXT PRIMARY KEY REFERENCES source_versions(id) ON DELETE CASCADE,
    document_id TEXT NOT NULL,
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    spans_json TEXT NOT NULL CHECK (json_valid(spans_json))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_source_version_text_states_document
    ON source_version_text_states(document_id);

CREATE TABLE IF NOT EXISTS source_effect_contributions (
    effect_id TEXT NOT NULL REFERENCES source_effects(id) ON DELETE CASCADE,
    contribution_id TEXT NOT NULL REFERENCES source_text_contributions(id) ON DELETE CASCADE,
    PRIMARY KEY (effect_id, contribution_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_source_effect_contributions_contribution
    ON source_effect_contributions(contribution_id);

CREATE TABLE IF NOT EXISTS editor_replica_updates (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision > 0),
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    operation_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN (
        -- codegen:EditorActorKind:start
        'user', 'agent', 'external', 'restore'
        -- codegen:EditorActorKind:end
    )),
    -- A person types or restores text through a client; a reload names the
    -- client that asked; agents and the filesystem name neither.
    person_id TEXT REFERENCES people(id),
    client_id TEXT NOT NULL DEFAULT '',
    update_bytes BLOB NOT NULL,
    vector BLOB NOT NULL,
    created_at TEXT NOT NULL,
    CHECK ((actor_kind IN (
        -- codegen:EditorActorKind.person_actor:start
        'user', 'restore'
        -- codegen:EditorActorKind.person_actor:end
    )) = (person_id IS NOT NULL)),
    PRIMARY KEY (document_id, revision)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_editor_replica_updates_person
    ON editor_replica_updates(person_id) WHERE person_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS editor_replica_receipts (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    accepted_revision INTEGER NOT NULL CHECK (accepted_revision > 0),
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    command_history BLOB,
    created_at TEXT NOT NULL,
    PRIMARY KEY (document_id, operation_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS editor_agent_receipts (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    held_version_id TEXT NOT NULL,
    publication_error TEXT NOT NULL DEFAULT '',
    publication_requested INTEGER NOT NULL CHECK (publication_requested IN (0, 1)),
    PRIMARY KEY (document_id, operation_id)
) STRICT, WITHOUT ROWID;

-- Replica IDs are allocated by the host and bound to the invoking client.
CREATE TABLE IF NOT EXISTS editor_replicas (
    role TEXT NOT NULL CHECK (role IN (
        -- codegen:EditorReplicaRole:start
        'person', 'agent', 'host', 'filesystem'
        -- codegen:EditorReplicaRole:end
    )),
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL,
    -- A person replica belongs to one person; only they may submit through it.
    person_id TEXT REFERENCES people(id),
    incarnation TEXT NOT NULL,
    replica_id INTEGER NOT NULL CHECK (replica_id BETWEEN 1 AND 4294967295),
    created_at TEXT NOT NULL,
    CHECK ((role = 'person') = (person_id IS NOT NULL)),
    PRIMARY KEY (document_id, replica_id),
    UNIQUE (document_id, role, incarnation)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_editor_replicas_person
    ON editor_replicas(person_id) WHERE person_id IS NOT NULL;

-- Open tabs retain document identity independently of collaboration presence.
CREATE TABLE IF NOT EXISTS editor_document_retention (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    client_id TEXT NOT NULL,
    person_id TEXT NOT NULL REFERENCES people(id),
    PRIMARY KEY (document_id, client_id, person_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_editor_document_retention_person
    ON editor_document_retention(person_id, client_id);

-- Read snapshots are a bounded cache; explicit save reservations protect their exact state.
CREATE TABLE IF NOT EXISTS editor_document_snapshots (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision > 0),
    payload BLOB NOT NULL,
    logical_bytes INTEGER NOT NULL CHECK (logical_bytes > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (document_id, revision)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_editor_snapshots_age ON editor_document_snapshots(created_at, document_id, revision);

CREATE TABLE IF NOT EXISTS editor_save_pins (
    operation_id TEXT PRIMARY KEY,
    document_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    client_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    FOREIGN KEY (document_id, revision) REFERENCES editor_document_snapshots(document_id, revision) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_editor_save_pins_snapshot ON editor_save_pins(document_id, revision);

-- Semantic edits keep CRDT undo metadata independently of replay compaction.
CREATE TABLE IF NOT EXISTS editor_document_changes (
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL CHECK (revision > 0),
    epoch INTEGER NOT NULL CHECK (epoch > 0),
    operation_id TEXT NOT NULL,
    actor_kind TEXT NOT NULL CHECK (actor_kind IN (
        -- codegen:EditorActorKind.document_actor:start
        'user', 'agent', 'restore'
        -- codegen:EditorActorKind.document_actor:end
    )),
    person_id TEXT REFERENCES people(id),
    client_id TEXT NOT NULL DEFAULT '',
    undo_bytes BLOB NOT NULL CHECK (
        json_valid(CAST(undo_bytes AS TEXT)) AND json_type(CAST(undo_bytes AS TEXT)) = 'array'
        AND (json_array_length(CAST(undo_bytes AS TEXT)) = 0
            OR json_type(CAST(undo_bytes AS TEXT), '$[0].meta') IS 'object')
    ),
    undo_units INTEGER NOT NULL CHECK (undo_units >= 0),
    reverted_by TEXT,
    created_at TEXT NOT NULL,
    CHECK ((actor_kind IN (
        -- codegen:EditorActorKind.person_actor:start
        'user', 'restore'
        -- codegen:EditorActorKind.person_actor:end
    )) = (person_id IS NOT NULL)),
    PRIMARY KEY (document_id, revision),
    UNIQUE (document_id, operation_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_editor_document_changes_person
    ON editor_document_changes(person_id) WHERE person_id IS NOT NULL;

-- Save intents spanning document and filesystem commits. origin says who
-- asked: the person through their editor replica, or an agent tool writing the
-- file the person has open.
CREATE TABLE IF NOT EXISTS editor_mutations (
    branch_id TEXT NOT NULL,
    id TEXT PRIMARY KEY,
    input_digest TEXT NOT NULL,
    client_id TEXT NOT NULL DEFAULT '',
    document_id TEXT NOT NULL REFERENCES editor_documents(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    expected_sha256 TEXT NOT NULL,
    after_sha256 TEXT NOT NULL,
    encoding TEXT NOT NULL,
    content TEXT NOT NULL,
    draft_revision INTEGER NOT NULL,
    checkpoint BLOB,
    before_checkpoint BLOB,
    eol TEXT NOT NULL CHECK (eol IN (
        -- values:internal/editorconfig.EndOfLine
        'lf', 'crlf'
    )),
    before_bytes BLOB,
    after_bytes BLOB,
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:EditorMutationStatus:start
        'prepared', 'file_applied', 'complete', 'conflict', 'failed'
        -- codegen:EditorMutationStatus:end
    )),
    session_id TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    replay_compacted INTEGER NOT NULL DEFAULT 0 CHECK (replay_compacted IN (0, 1)),
    response_json TEXT CHECK (response_json = '' OR json_valid(response_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    origin TEXT NOT NULL CHECK (origin IN (
        -- codegen:EditorActorKind.requests_mutation:start
        'user', 'agent'
        -- codegen:EditorActorKind.requests_mutation:end
    )),
    person_id TEXT REFERENCES people(id) CHECK ((origin = 'user') = (person_id IS NOT NULL)),
    tool_call_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX IF NOT EXISTS idx_editor_mutations_replay_cleanup ON editor_mutations(created_at)
    WHERE replay_compacted = 0 AND status IN (
        -- codegen:EditorMutationStatus.settled:start
        'complete', 'conflict', 'failed'
        -- codegen:EditorMutationStatus.settled:end
    );

CREATE INDEX IF NOT EXISTS idx_editor_mutations_person
    ON editor_mutations(person_id) WHERE person_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_editor_mutations_recovery
    ON editor_mutations(status, created_at)
    WHERE status IN (
        -- codegen:EditorMutationStatus.in_flight:start
        'prepared', 'file_applied'
        -- codegen:EditorMutationStatus.in_flight:end
    );

-- Journals source changes across storage and project files.
CREATE TABLE IF NOT EXISTS source_mutations (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- codegen:SourceMutationKind:start
        'write', 'batch_write', 'create', 'rename', 'copy', 'delete', 'restore'
        -- codegen:SourceMutationKind:end
    )),
    input_digest TEXT NOT NULL,
    plan_json TEXT NOT NULL CHECK (plan_json = '' OR json_valid(plan_json)),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:SourceMutationStatus:start
        'prepared', 'file_applied', 'committed', 'failed', 'diverged'
        -- codegen:SourceMutationStatus:end
    )),
    response_json TEXT CHECK (response_json = '' OR json_valid(response_json)),
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_source_mutations_recovery
    ON source_mutations(status, created_at)
    WHERE status IN (
        -- codegen:EditorMutationStatus.in_flight:start
        'prepared', 'file_applied'
        -- codegen:EditorMutationStatus.in_flight:end
    );

-- Lifecycle plans record exact paths and fingerprints.
CREATE TABLE IF NOT EXISTS source_history_entries (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- codegen:SourceHistoryKind:start
        'create', 'rename', 'move', 'copy', 'trash', 'delete'
        -- codegen:SourceHistoryKind:end
    )),
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:SourceHistoryState:start
        'applied', 'undone'
        -- codegen:SourceHistoryState:end
    )),
    undo_label TEXT NOT NULL,
    redo_label TEXT NOT NULL,
    undo_plan_json TEXT NOT NULL CHECK (json_valid(undo_plan_json)),
    redo_plan_json TEXT NOT NULL CHECK (json_valid(redo_plan_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    availability TEXT NOT NULL DEFAULT 'available' CHECK (availability IN (
        -- codegen:SourceHistoryAvailability:start
        'available', 'unavailable'
        -- codegen:SourceHistoryAvailability:end
    ))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_source_history_project_state
    ON source_history_entries(project_id, state, seq);

-- Durable user file operations survive client disconnects and host restarts.
CREATE TABLE IF NOT EXISTS source_file_requests (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    person_id TEXT NOT NULL REFERENCES people(id),
    operation TEXT NOT NULL,
    method TEXT NOT NULL,
    uri TEXT NOT NULL,
    session_id TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0 CHECK (turn >= 0),
    body BLOB NOT NULL,
    input_digest TEXT NOT NULL,
    root_scope TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:SourceFileRequestState:start
        'queued', 'running', 'completed', 'failed', 'canceled', 'interrupted'
        -- codegen:SourceFileRequestState:end
    )),
    phase TEXT NOT NULL,
    entries_processed INTEGER NOT NULL DEFAULT 0 CHECK (entries_processed >= 0),
    bytes_processed INTEGER NOT NULL DEFAULT 0 CHECK (bytes_processed >= 0),
    cancelable INTEGER NOT NULL DEFAULT 1 CHECK (cancelable IN (0,1)),
    response_status INTEGER NOT NULL DEFAULT 0,
    response_body TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    -- When the request reached its terminal state; set exactly when it has one.
    completed_at TEXT,
    -- Which transport response kind was first written ('result', 'accepted', or '' while pending).
    first_answer_kind TEXT NOT NULL DEFAULT '' CHECK (first_answer_kind IN ('',
        -- values:internal/fileops.FirstAnswerKind
        'result', 'accepted'
    )),
    CHECK ((completed_at IS NOT NULL) = (state IN (
        -- codegen:SourceFileRequestState.terminal:start
        'completed', 'failed', 'canceled', 'interrupted'
        -- codegen:SourceFileRequestState.terminal:end
    )))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_source_file_requests_project ON source_file_requests(project_id, person_id, CASE WHEN state IN (
    -- codegen:SourceFileRequestState.active:start
    'queued', 'running'
    -- codegen:SourceFileRequestState.active:end
) THEN 0 ELSE 1 END, COALESCE(completed_at, created_at) DESC, id);
CREATE INDEX IF NOT EXISTS idx_source_file_requests_recovery ON source_file_requests(id) WHERE state IN (
    -- codegen:SourceFileRequestState.recoverable:start
    'queued', 'running', 'failed', 'interrupted'
    -- codegen:SourceFileRequestState.recoverable:end
);
CREATE INDEX IF NOT EXISTS idx_source_file_requests_person ON source_file_requests(person_id);

-- Chat/workflow sessions bound to project_id (+ optional workspace_root_id).
CREATE TABLE IF NOT EXISTS sessions (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- The person who started the session; child sessions share their parent's.
    owner_person_id TEXT NOT NULL REFERENCES people(id),
    workspace_root_id TEXT REFERENCES project_roots(id) ON DELETE SET NULL,
    posture TEXT NOT NULL CHECK (posture IN (
        -- codegen:SessionPosture:start
        'spec', 'build', 'orchestrate', 'vet'
        -- codegen:SessionPosture:end
    )),
    workflow_id TEXT,
    workflow_version TEXT,
    agent_type TEXT,
    provider_id TEXT,
    model TEXT,
    parent_session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE CHECK (
        parent_session_id IS NULL OR (TRIM(parent_session_id) != '' AND parent_session_id != id)
    ),
    max_tool_loops INTEGER,
    compaction_generation INTEGER NOT NULL DEFAULT 0,
    transcript_seq INTEGER NOT NULL DEFAULT 0,
    transcript_ord INTEGER NOT NULL DEFAULT 0,
    title TEXT,
    status TEXT NOT NULL DEFAULT 'idle' CHECK (status IN (
        -- codegen:SessionStatus:start
        'preparing', 'idle', 'busy', 'error'
        -- codegen:SessionStatus:end
    )),
    doom_loop_json TEXT CHECK (doom_loop_json = '' OR json_valid(doom_loop_json)),
    scaffold_phase TEXT,
    created_at TEXT NOT NULL,
    -- When the transcript last gained a visible message. Record changes such as
    -- reading, pinning, and renaming move only updated_at.
    activity_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    -- When status last changed; NULL while it is still the status the session
    -- was created with, which began at created_at.
    status_changed_at TEXT,
    archived_at TEXT,
    -- Order among the project's pinned chats. Only active top-level chats pin.
    pin_rank INTEGER CHECK (
        pin_rank IS NULL OR
        (pin_rank > 0 AND parent_session_id IS NULL AND archived_at IS NULL)
    ),
    -- When the person last had this chat readable on screen. A turn that
    -- completed after this stamp is a result they have not seen yet.
    seen_at TEXT,
    root_session_id TEXT NOT NULL DEFAULT '' REFERENCES sessions(id) ON DELETE CASCADE,
    mode TEXT CHECK (mode IN (
        -- codegen:SessionMode:start
        'agent', 'ask'
        -- codegen:SessionMode:end
    )),
    started INTEGER NOT NULL DEFAULT 0 CHECK (
        started IN (0, 1) AND
        ((parent_session_id IS NULL AND id = root_session_id AND mode IS NOT NULL) OR
         (parent_session_id IS NOT NULL AND id != root_session_id AND mode IS NULL AND started = 0))
    ),
    upgraded_from_ask INTEGER NOT NULL DEFAULT 0 CHECK (
        upgraded_from_ask IN (0, 1, 2) AND
        (upgraded_from_ask = 0 OR (parent_session_id IS NULL AND id = root_session_id AND mode = 'agent' AND started = 1))
    ),
    scratch_name TEXT NOT NULL DEFAULT '' CHECK (
        scratch_name = '' OR (length(scratch_name) = 10 AND scratch_name NOT GLOB '*[^a-z2-7]*')
    ),
    worker_generation INTEGER NOT NULL DEFAULT 0 CHECK (worker_generation >= 0),
    -- How the last turn ended; NULL while a turn runs or none has ended.
    idle_disposition TEXT CHECK (idle_disposition IS NULL OR (status = 'idle' AND idle_disposition IN (
        -- codegen:SessionIdleDisposition:start
        'completed', 'user_stopped', 'turn_error', 'interrupted'
        -- codegen:SessionIdleDisposition:end
    ))),
    CHECK (
        (provider_id IS NULL AND model IS NULL) OR
        (provider_id IS NOT NULL AND model IS NOT NULL AND
         TRIM(provider_id) != '' AND TRIM(model) != '')
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_sessions_project_id ON sessions(project_id);
CREATE INDEX IF NOT EXISTS idx_sessions_owner_person ON sessions(owner_person_id);

CREATE TRIGGER IF NOT EXISTS sessions_child_shares_owner
BEFORE INSERT ON sessions
WHEN NEW.parent_session_id IS NOT NULL
 AND NEW.owner_person_id IS NOT (SELECT owner_person_id FROM sessions WHERE id = NEW.parent_session_id)
BEGIN
    SELECT RAISE(ABORT, 'a child session shares its parent''s owner');
END;

CREATE TRIGGER IF NOT EXISTS sessions_owner_immutable
BEFORE UPDATE OF owner_person_id ON sessions
BEGIN
    SELECT RAISE(ABORT, 'session ownership is immutable');
END;
CREATE INDEX IF NOT EXISTS idx_sessions_root_session ON sessions(root_session_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_scratch_name ON sessions(scratch_name) WHERE scratch_name != '';

CREATE TRIGGER IF NOT EXISTS sessions_child_shares_root
BEFORE INSERT ON sessions
WHEN NEW.parent_session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions p
    WHERE p.id = NEW.parent_session_id AND p.root_session_id = NEW.root_session_id
      AND p.project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'a child session shares its parent''s root');
END;

CREATE TRIGGER IF NOT EXISTS sessions_lineage_immutable
BEFORE UPDATE OF id, parent_session_id, root_session_id ON sessions
WHEN NEW.id IS NOT OLD.id OR NEW.parent_session_id IS NOT OLD.parent_session_id
    OR NEW.root_session_id IS NOT OLD.root_session_id
BEGIN
    SELECT RAISE(ABORT, 'session lineage is immutable');
END;

CREATE TRIGGER IF NOT EXISTS sessions_mode_latch
BEFORE UPDATE OF mode, started, upgraded_from_ask ON sessions
WHEN (OLD.started = 1 AND (NEW.started = 0 OR (OLD.mode = 'agent' AND NEW.mode IS NOT 'agent')))
  OR NEW.upgraded_from_ask < OLD.upgraded_from_ask
BEGIN
    SELECT RAISE(ABORT, 'started session cannot reset or return to Ask');
END;

CREATE VIEW IF NOT EXISTS session_mode_authority AS
SELECT s.id AS session_id, root.id AS root_session_id, root.mode, root.started, root.upgraded_from_ask
FROM sessions s
LEFT JOIN sessions parent ON parent.id = s.parent_session_id
LEFT JOIN sessions root ON root.id = s.root_session_id AND root.root_session_id = root.id
    AND root.parent_session_id IS NULL AND root.project_id = s.project_id
    AND root.owner_person_id = s.owner_person_id AND root.mode IN (
        -- codegen:SessionMode:start
        'agent', 'ask'
        -- codegen:SessionMode:end
    ) AND root.started IN (0, 1)
    AND root.upgraded_from_ask IN (0, 1, 2)
    AND ((s.id = root.id AND s.parent_session_id IS NULL) OR
         (s.id != root.id AND s.mode IS NULL AND s.started = 0 AND s.upgraded_from_ask = 0 AND parent.root_session_id = root.id
            AND parent.project_id = s.project_id AND parent.owner_person_id = s.owner_person_id));

CREATE INDEX IF NOT EXISTS idx_sessions_status
    ON sessions(status, id);
CREATE INDEX IF NOT EXISTS idx_sessions_active_activity
    ON sessions(project_id, activity_at, id)
    WHERE parent_session_id IS NULL AND archived_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_archived_activity
    ON sessions(project_id, activity_at, id)
    WHERE parent_session_id IS NULL AND archived_at IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_pinned
    ON sessions(project_id, pin_rank)
    WHERE pin_rank IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_active_created
    ON sessions(project_id, created_at, id)
    WHERE parent_session_id IS NULL AND archived_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_archived_created
    ON sessions(project_id, created_at, id)
    WHERE parent_session_id IS NULL AND archived_at IS NOT NULL;

-- Managed-secret metadata. Values live only in the credential vault.
CREATE TABLE IF NOT EXISTS managed_secrets (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- The owning chat's root session. Deleting the chat revokes nothing.
    chat_session_id TEXT,
    created_by_session_id TEXT CHECK (created_by_session_id IS NULL OR length(trim(created_by_session_id)) > 0),
    -- The person who supplied or marked the value; agent-authored origins name none.
    created_by_person_id TEXT REFERENCES people(id),
    scope TEXT NOT NULL CHECK (scope IN (
        -- codegen:ManagedSecretScope:start
        'chat', 'project'
        -- codegen:ManagedSecretScope:end
    )),
    name TEXT NOT NULL CHECK (length(trim(name)) BETWEEN 1 AND 80),
    purpose TEXT NOT NULL DEFAULT '' CHECK (length(purpose) <= 240),
    origin TEXT NOT NULL CHECK (origin IN (
        -- codegen:ManagedSecretOrigin:start
        'generated', 'ask_user_response', 'detected', 'file_marked', 'composer_marked', 'settings_entered', 'cookie_jar', 'token_jar'
        -- codegen:ManagedSecretOrigin:end
    )),
    format TEXT CHECK (format IN (
        -- codegen:ManagedSecretFormat:start
        'base64url', 'hex', 'alphanumeric'
        -- codegen:ManagedSecretFormat:end
    )),
    entropy_bits INTEGER CHECK (entropy_bits BETWEEN 128 AND 1024),
    operation_id TEXT NOT NULL CHECK (length(trim(operation_id)) > 0),
    created_at TEXT NOT NULL CHECK (created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    agent_use_ends_at TEXT,
    revoked_at TEXT CHECK (revoked_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    revoked_by TEXT CHECK (revoked_by IN (
        -- codegen:ManagedSecretRevoker:start
        'person', 'agent'
        -- codegen:ManagedSecretRevoker:end
    )),
    revoked_by_person_id TEXT REFERENCES people(id),
    variable TEXT NOT NULL DEFAULT '' CHECK (length(variable) <= 64),
    CHECK (
        (scope = 'chat' AND chat_session_id IS NOT NULL) OR
        (scope = 'project' AND chat_session_id IS NULL)
    ),
    CHECK (
        (origin IN (
            -- codegen:ManagedSecretOrigin.person_supplied:start
            'ask_user_response', 'file_marked', 'composer_marked', 'settings_entered'
            -- codegen:ManagedSecretOrigin.person_supplied:end
        ))
        = (created_by_person_id IS NOT NULL)
    ),
    CHECK ((revoked_at IS NULL) = (revoked_by IS NULL)),
    CHECK ((COALESCE(revoked_by, '') = 'person') = (revoked_by_person_id IS NOT NULL)),
    CHECK (
        (origin = 'generated' AND format IS NOT NULL AND entropy_bits IS NOT NULL) OR
        (origin <> 'generated' AND format IS NULL AND entropy_bits IS NULL)
    ),
    -- Settings entries and file marks are project-scoped and sessionless.
    CHECK (
        (origin IN (
            -- codegen:ManagedSecretOrigin.project_entered:start
            'file_marked', 'settings_entered'
            -- codegen:ManagedSecretOrigin.project_entered:end
        ) AND created_by_session_id IS NULL AND scope = 'project') OR
        (origin NOT IN (
            -- codegen:ManagedSecretOrigin.project_entered:start
            'file_marked', 'settings_entered'
            -- codegen:ManagedSecretOrigin.project_entered:end
        ) AND created_by_session_id IS NOT NULL)
    ),
    UNIQUE(project_id, created_by_session_id, operation_id)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_managed_secrets_project
    ON managed_secrets(project_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_managed_secrets_chat
    ON managed_secrets(chat_session_id, created_at, id)
    WHERE chat_session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_managed_secrets_creator
    ON managed_secrets(created_by_session_id)
    WHERE created_by_session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_managed_secrets_created_by_person
    ON managed_secrets(created_by_person_id)
    WHERE created_by_person_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_managed_secrets_revoked_by_person
    ON managed_secrets(revoked_by_person_id)
    WHERE revoked_by_person_id IS NOT NULL;
-- Sessionless operations need their own idempotency index.
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secrets_marked_operation
    ON managed_secrets(project_id, operation_id)
    WHERE created_by_session_id IS NULL;
-- Variable names are reserved within their scope for the lifetime of the record
-- (including revoked and expired records); cookie and token jars hold ''.
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secrets_variable_project
    ON managed_secrets(project_id, variable)
    WHERE scope = 'project' AND variable <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secrets_variable_chat
    ON managed_secrets(project_id, chat_session_id, variable)
    WHERE scope = 'chat' AND variable <> '';

-- A live jar has one identity per chat or project; revocation releases its name.
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_cookie_jars_chat
    ON managed_secrets(project_id, chat_session_id, name)
    WHERE origin = 'cookie_jar' AND scope = 'chat' AND revoked_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_cookie_jars_project
    ON managed_secrets(project_id, name)
    WHERE origin = 'cookie_jar' AND scope = 'project' AND revoked_at IS NULL;

-- Applied response operations contain no protected cookie bytes. A null secret
-- records an empty first exchange without minting a capability.
CREATE TABLE IF NOT EXISTS managed_cookie_jar_saves (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    chat_session_id TEXT NOT NULL CHECK (length(trim(chat_session_id)) > 0),
    session_id TEXT NOT NULL CHECK (length(trim(session_id)) > 0),
    operation_id TEXT NOT NULL CHECK (length(trim(operation_id)) > 0),
    name TEXT NOT NULL,
    secret_id TEXT REFERENCES managed_secrets(id) ON DELETE CASCADE,
    PRIMARY KEY (project_id, session_id, operation_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_managed_cookie_jar_saves_secret
    ON managed_cookie_jar_saves(secret_id);

-- A live token jar has one identity per chat or project; revocation releases its name.
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_token_jars_chat
    ON managed_secrets(project_id, chat_session_id, name)
    WHERE origin = 'token_jar' AND scope = 'chat' AND revoked_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_token_jars_project
    ON managed_secrets(project_id, name)
    WHERE origin = 'token_jar' AND scope = 'project' AND revoked_at IS NULL;

CREATE TABLE IF NOT EXISTS managed_token_jar_saves (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    chat_session_id TEXT NOT NULL CHECK (length(trim(chat_session_id)) > 0),
    session_id TEXT NOT NULL CHECK (length(trim(session_id)) > 0),
    operation_id TEXT NOT NULL CHECK (length(trim(operation_id)) > 0),
    name TEXT NOT NULL,
    secret_id TEXT REFERENCES managed_secrets(id) ON DELETE CASCADE,
    PRIMARY KEY (project_id, session_id, operation_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_managed_token_jar_saves_secret
    ON managed_token_jar_saves(secret_id);

-- Replacements add versions while keeping the capability id stable.
CREATE TABLE IF NOT EXISTS managed_secret_versions (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    secret_id TEXT NOT NULL REFERENCES managed_secrets(id) ON DELETE CASCADE,
    version INTEGER NOT NULL CHECK (version >= 1),
    created_at TEXT NOT NULL CHECK (created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    retired_at TEXT CHECK (retired_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    UNIQUE(secret_id, version)
) STRICT;

-- Exactly one version is current.
CREATE UNIQUE INDEX IF NOT EXISTS idx_managed_secret_versions_current
    ON managed_secret_versions(secret_id)
    WHERE retired_at IS NULL;

-- Value-free reference resolution attempts; unlinked session ids preserve history.
CREATE TABLE IF NOT EXISTS managed_secret_uses (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    secret_id TEXT NOT NULL REFERENCES managed_secrets(id) ON DELETE CASCADE,
    version INTEGER CHECK (version IS NULL OR version >= 1),
    tool_name TEXT NOT NULL CHECK (length(trim(tool_name)) > 0),
    session_id TEXT,
    chat_session_id TEXT,
    outcome TEXT NOT NULL CHECK (
        outcome IN (
        -- codegen:ManagedSecretUseOutcome:start
        'resolved', 'revoked', 'agent_use_expired', 'unavailable', 'out_of_scope'
        -- codegen:ManagedSecretUseOutcome:end
    )
    ),
    tool_call_id TEXT,
    delivery TEXT NOT NULL DEFAULT 'not_dispatched' CHECK (delivery IN (
        -- codegen:ManagedSecretDelivery:start
        'pending', 'not_dispatched', 'withheld', 'handed_off', 'redacted'
        -- codegen:ManagedSecretDelivery:end
    )),
    -- Recipients the approval that released this use reviewed, as
    -- [{"label", "surface"}]. Empty until a release covers the use.
    recipients_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(recipients_json) AND json_type(recipients_json) = 'array'),
    -- The vault unlock a person-held value left under, when it was one.
    unlock_id TEXT CHECK (unlock_id IS NULL OR length(unlock_id) = 36),
    used_at TEXT NOT NULL CHECK (used_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z')
) STRICT;

CREATE INDEX IF NOT EXISTS idx_managed_secret_uses_secret
    ON managed_secret_uses(secret_id, used_at, id);

-- Presence-verified reveals to a person's own view, without values or proofs.
CREATE TABLE IF NOT EXISTS managed_secret_reveals (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    secret_id TEXT NOT NULL REFERENCES managed_secrets(id) ON DELETE CASCADE,
    version INTEGER NOT NULL CHECK (version >= 1),
    authenticator TEXT NOT NULL CHECK (
        authenticator IN (
            -- codegen:PresenceAuthenticator:start
            'macos_user_presence', 'windows_user_presence', 'linux_user_presence', 'linux_app_password'
            -- codegen:PresenceAuthenticator:end
        )
    ),
    window_label TEXT NOT NULL CHECK (length(trim(window_label)) BETWEEN 1 AND 120),
    person_id TEXT NOT NULL REFERENCES people(id),
    revealed_at TEXT NOT NULL CHECK (revealed_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z')
) STRICT;

CREATE INDEX IF NOT EXISTS idx_managed_secret_reveals_secret
    ON managed_secret_reveals(secret_id, revealed_at, id);
CREATE INDEX IF NOT EXISTS idx_managed_secret_reveals_person
    ON managed_secret_reveals(person_id);

-- Unlocks a person's verified presence opened for one chat's use of values
-- they hold. Open unlocks live only in engine memory; these rows are their
-- audit, and one still open when the engine stopped closes as restart at the
-- next boot.
CREATE TABLE IF NOT EXISTS vault_unlocks (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- The chat's root session; unlinked ids preserve history after deletion.
    chat_session_id TEXT NOT NULL CHECK (length(trim(chat_session_id)) > 0),
    person_id TEXT NOT NULL REFERENCES people(id),
    authenticator TEXT NOT NULL CHECK (
        authenticator IN (
            -- codegen:PresenceAuthenticator:start
            'macos_user_presence', 'windows_user_presence', 'linux_user_presence', 'linux_app_password'
            -- codegen:PresenceAuthenticator:end
        )
    ),
    window_label TEXT NOT NULL CHECK (length(trim(window_label)) BETWEEN 1 AND 120),
    unlocked_at TEXT NOT NULL CHECK (unlocked_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    ended_at TEXT CHECK (ended_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    end_reason TEXT CHECK (end_reason IN (
        -- values:internal/presence.EndReason
        'idle', 'ceiling', 'screen_locked', 'sleep', 'away', 'app_quit', 'manual', 'renewed', 'restart'
    )),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_vault_unlocks_project_chat
    ON vault_unlocks(project_id, chat_session_id, unlocked_at, id);
CREATE INDEX IF NOT EXISTS idx_vault_unlocks_person
    ON vault_unlocks(person_id);
CREATE INDEX IF NOT EXISTS idx_vault_unlocks_open
    ON vault_unlocks(id)
    WHERE ended_at IS NULL;

-- Credential-file values a model wrote from its own tool arguments. A model
-- already holds these bytes, so reading the file back is no disclosure.
-- Value-free: a device-keyed fingerprint names the bytes.
CREATE TABLE IF NOT EXISTS credential_authored_values (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL CHECK (length(trim(root_id)) > 0),
    path TEXT NOT NULL CHECK (length(trim(path)) > 0),
    value_fingerprint TEXT NOT NULL CHECK (length(value_fingerprint) > 0),
    session_id TEXT NOT NULL CHECK (length(trim(session_id)) > 0),
    tool_call_id TEXT NOT NULL,
    created_at TEXT NOT NULL CHECK (created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z'),
    PRIMARY KEY (project_id, root_id, path, value_fingerprint)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER project_session_stats_insert
AFTER INSERT ON sessions
BEGIN
    UPDATE projects
    SET session_count = session_count + 1,
        last_session_activity_at = CASE
            WHEN last_session_activity_at IS NULL OR NEW.activity_at > last_session_activity_at
            THEN NEW.activity_at ELSE last_session_activity_at END
    WHERE id = NEW.project_id;
END;

CREATE TRIGGER project_session_stats_update_activity
AFTER UPDATE OF activity_at ON sessions
WHEN OLD.project_id = NEW.project_id
BEGIN
    UPDATE projects
    SET last_session_activity_at = (SELECT MAX(activity_at) FROM sessions WHERE project_id = NEW.project_id)
    WHERE id = NEW.project_id;
END;

CREATE TRIGGER project_session_stats_update_project
AFTER UPDATE OF project_id ON sessions
WHEN OLD.project_id != NEW.project_id
BEGIN
    UPDATE projects
    SET session_count = session_count - 1,
        last_session_activity_at = (SELECT MAX(activity_at) FROM sessions WHERE project_id = OLD.project_id)
    WHERE id = OLD.project_id;
    UPDATE projects
    SET session_count = session_count + 1,
        last_session_activity_at = CASE
            WHEN last_session_activity_at IS NULL OR NEW.activity_at > last_session_activity_at
            THEN NEW.activity_at ELSE last_session_activity_at END
    WHERE id = NEW.project_id;
END;

CREATE TRIGGER project_session_stats_delete
AFTER DELETE ON sessions
BEGIN
    UPDATE projects
    SET session_count = session_count - 1,
        last_session_activity_at = (SELECT MAX(activity_at) FROM sessions WHERE project_id = OLD.project_id)
    WHERE id = OLD.project_id;
END;

-- Reopening a project (last_opened_at advancing) is the only "warm it back up"
-- signal the density pass needs; recompressed bytes are never physically
-- moved, so there is nothing else to reverse.
CREATE TRIGGER IF NOT EXISTS projects_reopen_resets_storage_tier
AFTER UPDATE OF last_opened_at ON projects
WHEN NEW.last_opened_at > OLD.last_opened_at AND OLD.storage_tier != 'hot'
BEGIN
    UPDATE projects SET storage_tier = 'hot' WHERE id = NEW.id;
END;

CREATE INDEX IF NOT EXISTS idx_projects_storage_tier_idle
    ON projects(storage_tier, last_opened_at) WHERE storage_tier = 'hot';
CREATE INDEX IF NOT EXISTS idx_sessions_workspace_root ON sessions(workspace_root_id);
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session_id);

-- Durable delivery buffer drained after publication.
-- session_id remains a routing label through session deletion.
CREATE TABLE event_outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_id TEXT NOT NULL UNIQUE,
    topic TEXT NOT NULL,
    project_id TEXT NOT NULL,
    session_id TEXT,
    facet TEXT,
    entity_revision INTEGER NOT NULL DEFAULT 0 CHECK (entity_revision >= 0),
    data_json TEXT NOT NULL CHECK (data_json = '' OR json_valid(data_json)),
    -- Delivery diagnostics for the next retry.
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX idx_event_outbox_id ON event_outbox(id);

-- Workflow execution spans bound to sessions.
CREATE TABLE IF NOT EXISTS workflow_runs (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    workflow_id TEXT NOT NULL,
    workflow_version TEXT NOT NULL,
    attach_policy TEXT NOT NULL DEFAULT '' CHECK (attach_policy IN ('',
        -- values:internal/workflow/definition.AttachPolicy
        'session_create'
    )),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:WorkflowRunStatus:start
        'running', 'paused', 'paused_on_child', 'complete', 'failed', 'canceled', 'interrupted'
        -- codegen:WorkflowRunStatus:end
    )),
    parent_run_id TEXT REFERENCES workflow_runs(id) ON DELETE SET NULL CHECK (
        parent_run_id IS NULL OR parent_run_id != id
    ),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0),
    current_phase TEXT NOT NULL,
    project_dir TEXT NOT NULL DEFAULT '',
    vars_json TEXT NOT NULL DEFAULT '{}' CHECK (vars_json = '' OR json_valid(vars_json)),
    blueprint_path TEXT,
    pause_reason TEXT,
    failure_json TEXT,
    start_message_id TEXT,
    end_message_id TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    paused_at TEXT,
    -- When the run reached its terminal status; set exactly when it has one.
    completed_at TEXT,
    review_revision INTEGER NOT NULL DEFAULT 0 CHECK (review_revision >= 0),
    -- Set by a pause that lets no worker start until the run goes on.
    holds_workers INTEGER NOT NULL DEFAULT 0 CHECK (holds_workers IN (0, 1)),
    CHECK (
        (completed_at IS NOT NULL) = (status IN (
            -- codegen:WorkflowRunStatus.terminal:start
            'complete', 'failed', 'canceled', 'interrupted'
            -- codegen:WorkflowRunStatus.terminal:end
        ))
    ),
    CHECK (
        (status = 'failed' AND failure_json IS NOT NULL AND json_valid(failure_json)
            AND json_type(failure_json, '$.code') = 'text' AND TRIM(json_extract(failure_json, '$.code')) != ''
            AND json_type(failure_json, '$.message') = 'text' AND TRIM(json_extract(failure_json, '$.message')) != ''
            AND json_type(failure_json, '$.retryable') IN ('true', 'false'))
        OR (status != 'failed' AND failure_json IS NULL)
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_workflow_runs_session ON workflow_runs(session_id, status);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_parent ON workflow_runs(parent_run_id);
CREATE INDEX IF NOT EXISTS idx_workflow_runs_project_blueprint
    ON workflow_runs(project_id, blueprint_path, status, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_workflow_runs_one_active_root
    ON workflow_runs(session_id)
    WHERE parent_run_id IS NULL AND status IN (
        -- codegen:WorkflowRunStatus.active:start
        'running', 'paused', 'paused_on_child'
        -- codegen:WorkflowRunStatus.active:end
    );
CREATE UNIQUE INDEX IF NOT EXISTS idx_workflow_runs_one_active_child
    ON workflow_runs(session_id)
    WHERE parent_run_id IS NOT NULL AND status IN (
        -- codegen:WorkflowRunStatus.active:start
        'running', 'paused', 'paused_on_child'
        -- codegen:WorkflowRunStatus.active:end
    );

CREATE TABLE IF NOT EXISTS workflow_run_page_ordinals (
    ordinal INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL UNIQUE REFERENCES workflow_runs(id) ON DELETE CASCADE
) STRICT;

-- Workflow command receipts bind operation ids to run revisions.
CREATE TABLE IF NOT EXISTS workflow_commands (
    operation_id TEXT NOT NULL UNIQUE,
    run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    source_revision INTEGER NOT NULL CHECK (source_revision > 0),
    kind TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    result_revision INTEGER NOT NULL CHECK (result_revision > source_revision),
    response_json TEXT NOT NULL CHECK (response_json = '' OR json_valid(response_json)),
    rejection_json TEXT NOT NULL DEFAULT '' CHECK (rejection_json = '' OR json_valid(rejection_json)),
    committed_at TEXT NOT NULL,
    PRIMARY KEY (run_id, source_revision)
) STRICT, WITHOUT ROWID;

-- Workflow start receipts keyed by client operation id.
CREATE TABLE IF NOT EXISTS workflow_start_operations (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    input_digest TEXT NOT NULL,
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    response_json TEXT NOT NULL CHECK (response_json = '' OR json_valid(response_json)),
    committed_at TEXT NOT NULL
) STRICT;

-- Workflow cleanup journal.
CREATE TABLE IF NOT EXISTS workflow_teardown_operations (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    source_revision INTEGER NOT NULL CHECK (source_revision >= 1),
    cancel_scope TEXT NOT NULL CHECK (cancel_scope IN (
        -- values:internal/workflow/runstate.WorkerCancelScope
        'none', 'running', 'all'
    )),
    abort_delegation INTEGER NOT NULL DEFAULT 0 CHECK (abort_delegation IN (0, 1)),
    reason TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN (
        -- codegen:WorkflowTeardownStatus:start
        'pending', 'complete'
        -- codegen:WorkflowTeardownStatus:end
    )),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (run_id, source_revision)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_workflow_teardown_pending
    ON workflow_teardown_operations(status, created_at);

-- Review verdict receipts spanning SQLite and evidence JSONL.
CREATE TABLE IF NOT EXISTS workflow_verdict_operations (
    tool_call_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    source_revision INTEGER NOT NULL CHECK (source_revision > 0),
    phase TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    evidence_record_id TEXT NOT NULL UNIQUE,
    evidence_json TEXT NOT NULL CHECK (evidence_json = '' OR json_valid(evidence_json)),
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:WorkflowVerdictOperationStatus:start
        'prepared', 'evidence_applied', 'committed', 'diverged'
        -- codegen:WorkflowVerdictOperationStatus:end
    )
    ),
    response_json TEXT CHECK (response_json = '' OR json_valid(response_json)),
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    evidence_published INTEGER NOT NULL DEFAULT 0 CHECK (evidence_published IN (0, 1))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_workflow_verdict_operations_recovery
    ON workflow_verdict_operations(status, created_at, tool_call_id)
    WHERE status IN (
        -- codegen:WorkflowVerdictOperationStatus.in_flight:start
        'prepared', 'evidence_applied'
        -- codegen:WorkflowVerdictOperationStatus.in_flight:end
    ) OR (status = 'committed' AND evidence_published = 0);

-- Prompt admission receipts independent of provider execution.
-- Recovery resumes user receipts and interrupts host receipts.
CREATE TABLE IF NOT EXISTS prompt_submissions (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    admission_seq INTEGER NOT NULL CHECK (admission_seq > 0),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    input_digest TEXT NOT NULL,
    input_json TEXT NOT NULL CHECK (input_json = '' OR json_valid(input_json)),
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:PromptSubmissionStatus:start
        'queued', 'running', 'complete', 'failed', 'interrupted', 'canceled'
        -- codegen:PromptSubmissionStatus:end
    )
    ),
    claim_token TEXT,
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    started_at TEXT,
    completed_at TEXT,
    origin TEXT NOT NULL CHECK (
        origin IN (
        -- values:internal/session/store.PromptSubmissionOrigin
        'user', 'loop_wake', 'worker_closeout', 'grounding_retry'
    )
    ),
    -- Notice code for `error`, so a failure read back classifies as it did when raised.
    error_code TEXT NOT NULL DEFAULT '',
    -- The person who sent a user prompt; host-initiated turns have none.
    submitted_by TEXT REFERENCES people(id),
    CHECK ((origin = 'user') = (submitted_by IS NOT NULL))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_prompt_submissions_dispatch
    ON prompt_submissions(status, session_id, admission_seq);
CREATE UNIQUE INDEX IF NOT EXISTS idx_prompt_submissions_session_admission
    ON prompt_submissions(session_id, admission_seq);
CREATE INDEX IF NOT EXISTS idx_prompt_submissions_submitted_by
    ON prompt_submissions(submitted_by) WHERE submitted_by IS NOT NULL;

-- A turn is the durable unit of coordinator execution. Admission receipts may
-- be coalesced into one turn, and one turn may have several crash/retry attempts.
-- The row holds current state only; attempt and output history is append-only.
CREATE TABLE IF NOT EXISTS turns (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    origin TEXT NOT NULL CHECK (
        origin IN (
        -- codegen:TurnOrigin:start
        'user', 'loop_wake', 'worker', 'worker_closeout', 'grounding_retry'
        -- codegen:TurnOrigin:end
    )
    ),
    input_json TEXT NOT NULL CHECK (input_json = '' OR json_valid(input_json)),
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:TurnStatus:start
        'running', 'recovering', 'complete', 'failed', 'interrupted'
        -- codegen:TurnStatus:end
    )
    ),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0),
    active_attempt_id TEXT,
    final_output_id TEXT,
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT,
    -- When the turn last did durable work: its start, a checkpoint, or its
    -- finish. Recovery and resume fence the head without moving it, so an
    -- abandoned turn clock stops where the work stopped.
    progressed_at TEXT NOT NULL,
    continuation_handoff INTEGER NOT NULL DEFAULT 0 CHECK (continuation_handoff IN (-1, 0, 1)),
    -- What stopped an interrupted turn; '' when it was something else or is not known.
    stopped_by TEXT NOT NULL DEFAULT '' CHECK (stopped_by = '' OR stopped_by IN (
        -- values:internal/session/store.TurnStop
        'person', 'app_exit', 'app_loss'
    )),
    -- 1 once the turn was recovered from an app that ended without exiting.
    loss_recovered INTEGER NOT NULL DEFAULT 0 CHECK (loss_recovered IN (0, 1))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_turns_session_created
    ON turns(session_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_turns_project
    ON turns(project_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_turns_recovery
    ON turns(status, updated_at, id)
    WHERE status IN (
        -- codegen:TurnStatus.unpublished:start
        'running', 'recovering'
        -- codegen:TurnStatus.unpublished:end
    );
-- The attention view reads the newest completed turn per session on every
-- rebuild; this keeps that a per-session index lookup rather than a scan.
CREATE INDEX IF NOT EXISTS idx_turns_session_completed
    ON turns(session_id, completed_at)
    WHERE status = 'complete';

CREATE TABLE IF NOT EXISTS turn_submissions (
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    submission_id TEXT NOT NULL UNIQUE REFERENCES prompt_submissions(id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK (position >= 0),
    PRIMARY KEY (turn_id, position)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS worker_turns (
    turn_id TEXT PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE,
    worker_job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_worker_turns_job
    ON worker_turns(worker_job_id);

CREATE TABLE IF NOT EXISTS turn_attempts (
    id TEXT PRIMARY KEY,
    turn_id TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    attempt INTEGER NOT NULL CHECK (attempt > 0),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:TurnStatus.attempt:start
        'running', 'complete', 'failed', 'interrupted'
        -- codegen:TurnStatus.attempt:end
    )),
    phase TEXT NOT NULL CHECK (
        phase IN (
        -- values:internal/session/store.TurnPhase
        'preparing', 'model', 'tools', 'decision', 'finalizing', 'complete'
    )
    ),
    checkpoint_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(checkpoint_json)),
    error TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT,
    UNIQUE (turn_id, attempt)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_turn_attempts_turn
    ON turn_attempts(turn_id, attempt);

-- Provider output is recorded here once, when it settles, and is immutable.
-- content, tool_calls, and reasoning are packed into one content-addressed
-- envelope blob (content_blob_objects); empty sha256 means no body.
CREATE TABLE IF NOT EXISTS model_outputs (
    id TEXT PRIMARY KEY,
    turn_attempt_id TEXT NOT NULL REFERENCES turn_attempts(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    iteration INTEGER NOT NULL CHECK (iteration > 0),
    scripted INTEGER NOT NULL DEFAULT 0 CHECK (scripted IN (0, 1)),
    message_id TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    content_blob_sha256 TEXT NOT NULL DEFAULT '' CHECK (
        content_blob_sha256 = '' OR length(content_blob_sha256) = 64
    ),
    finish_reason TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    settled_at TEXT NOT NULL,
    UNIQUE (turn_attempt_id, iteration)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_model_outputs_session_settled
    ON model_outputs(session_id, settled_at, id);
CREATE INDEX IF NOT EXISTS idx_model_outputs_session_message
    ON model_outputs(session_id, message_id);
CREATE INDEX IF NOT EXISTS idx_model_outputs_content_blob
    ON model_outputs(project_id, content_blob_sha256) WHERE content_blob_sha256 != '';

CREATE TRIGGER IF NOT EXISTS model_outputs_project_session_insert
BEFORE INSERT ON model_outputs
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'model_outputs project_id differs from session');
END;

CREATE TABLE IF NOT EXISTS model_output_projections (
    model_output_id TEXT PRIMARY KEY REFERENCES model_outputs(id) ON DELETE CASCADE,
    message_seq INTEGER NOT NULL CHECK (message_seq > 0),
    projected_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS session_turn_heads (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL UNIQUE REFERENCES turns(id) ON DELETE CASCADE,
    closeout_attempt_id TEXT REFERENCES turn_attempts(id) ON DELETE SET NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_session_turn_heads_closeout ON session_turn_heads(closeout_attempt_id);

CREATE TABLE IF NOT EXISTS session_model_limits (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    response_limit INTEGER NOT NULL CHECK (response_limit > 0),
    exhausted_attempt_id TEXT REFERENCES turn_attempts(id) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_session_model_limits_attempt ON session_model_limits(exhausted_attempt_id);

CREATE TABLE IF NOT EXISTS turn_attempt_closeouts (
    turn_attempt_id TEXT PRIMARY KEY REFERENCES turn_attempts(id) ON DELETE CASCADE,
    closeout_json TEXT NOT NULL CHECK (json_valid(closeout_json))
) STRICT;

CREATE TABLE IF NOT EXISTS prompt_attachment_blobs (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    blob_id TEXT NOT NULL,
    byte_size INTEGER NOT NULL CHECK (byte_size >= 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, blob_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_prompt_attachment_blobs_project_created
    ON prompt_attachment_blobs(project_id, created_at, blob_id);

-- Prompt admission retains attachments until the transcript transaction transfers them.
CREATE TABLE IF NOT EXISTS prompt_attachment_admissions (
    submission_id TEXT NOT NULL REFERENCES prompt_submissions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    blob_id TEXT NOT NULL,
    PRIMARY KEY (submission_id, blob_id),
    FOREIGN KEY (project_id, blob_id)
        REFERENCES prompt_attachment_blobs(project_id, blob_id)
) STRICT, WITHOUT ROWID;

-- Terminal receipts release their prompt-admission attachment claims.
CREATE TRIGGER IF NOT EXISTS release_terminal_prompt_attachment_admissions
AFTER UPDATE OF status ON prompt_submissions
WHEN NEW.status IN (
    -- codegen:PromptSubmissionStatus.terminal:start
    'complete', 'failed', 'interrupted', 'canceled'
    -- codegen:PromptSubmissionStatus.terminal:end
)
BEGIN
    DELETE FROM prompt_attachment_admissions WHERE submission_id = NEW.id;
END;

-- Immutable session ordering. Each entry is one transcript slot; the message
-- row that fills it carries the payload and its typed links.
CREATE TABLE IF NOT EXISTS session_entries (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ord INTEGER NOT NULL CHECK (ord > 0),
    created_at TEXT NOT NULL,
    UNIQUE (session_id, ord)
) STRICT;

-- Durable transcript payload and API read model. Human/host utterance payloads
-- are facts here; model-output and worker-result fields are repairable
-- projections from their stronger execution facts.
CREATE TABLE IF NOT EXISTS messages (
    id TEXT PRIMARY KEY,
    entry_id TEXT NOT NULL UNIQUE REFERENCES session_entries(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN (
        -- codegen:MessageRole:start
        'user', 'assistant', 'tool', 'system'
        -- codegen:MessageRole:end
    )),
    content TEXT NOT NULL,
    origin TEXT NOT NULL CHECK (origin IN (
        -- codegen:MessageOrigin:start
        'host', 'user', 'model', 'tool', 'peer_agent', 'project', 'attachment', 'retrieval', 'unknown'
        -- codegen:MessageOrigin:end
    )),
    authority TEXT NOT NULL CHECK (authority IN (
        -- values:pkg/api.ContentAuthority
        'system', 'developer', 'user', 'none', 'unknown'
    )),
    trust_tier TEXT NOT NULL CHECK (trust_tier IN (
        -- values:pkg/api.ContentTrustTier
        'trusted', 'untrusted', 'unknown'
    )),
    -- The person who wrote a prompt message. Other user-role rows, such as a
    -- coordinator's worker assignment, have none.
    author_person_id TEXT REFERENCES people(id) CHECK (author_person_id IS NULL OR role = 'user'),
    content_parts_json TEXT CHECK (content_parts_json = '' OR json_valid(content_parts_json)),
    host_secret_redaction_json TEXT CHECK (host_secret_redaction_json = '' OR json_valid(host_secret_redaction_json)),
    kind TEXT NOT NULL DEFAULT '',
    host_signal_id TEXT NOT NULL DEFAULT '',
    workflow_run_id TEXT REFERENCES workflow_runs(id) ON DELETE SET NULL,
    worker_job_id TEXT REFERENCES worker_jobs(id) ON DELETE SET NULL,
    workflow_boundary_json TEXT CHECK (workflow_boundary_json = '' OR json_valid(workflow_boundary_json)),
    progress_complete_json TEXT CHECK (progress_complete_json = '' OR json_valid(progress_complete_json)),
    progress_update_json TEXT CHECK (progress_update_json = '' OR json_valid(progress_update_json)),
    workflow_feedback_json TEXT CHECK (workflow_feedback_json = '' OR json_valid(workflow_feedback_json)),
    workflow_explain_json TEXT CHECK (workflow_explain_json = '' OR json_valid(workflow_explain_json)),
    index_warming_json TEXT CHECK (index_warming_json = '' OR json_valid(index_warming_json)),
    blueprint_json TEXT CHECK (blueprint_json = '' OR json_valid(blueprint_json)),
    artifact_ids_json TEXT CHECK (artifact_ids_json = '' OR json_valid(artifact_ids_json)),
    evidence_handles_json TEXT CHECK (evidence_handles_json = '' OR json_valid(evidence_handles_json)),
    tool_calls_json TEXT CHECK (tool_calls_json = '' OR json_valid(tool_calls_json)),
    tool_result_json TEXT CHECK (tool_result_json = '' OR json_valid(tool_result_json)),
    tool_result_call_id TEXT GENERATED ALWAYS AS (
        COALESCE(json_extract(tool_result_json, '$.tool_call_id'), '')
    ) STORED,
    worker_summary_json TEXT CHECK (worker_summary_json = '' OR json_valid(worker_summary_json)),
    grounding_json TEXT CHECK (grounding_json = '' OR json_valid(grounding_json)),
    navigation_refs_json TEXT CHECK (navigation_refs_json IS NULL OR (
        json_valid(navigation_refs_json)
        AND json_extract(navigation_refs_json, '$.v') IS 1
        AND json_type(navigation_refs_json, '$.refs') IS 'array'
        AND json_type(navigation_refs_json, '$.context.locations') IS 'array'
        AND (json_type(navigation_refs_json, '$.context.truncated') IS 'true'
             OR json_type(navigation_refs_json, '$.context.truncated') IS 'false')
        AND (json_array_length(navigation_refs_json, '$.refs') = 0
             OR json_type(navigation_refs_json, '$.refs[0].status') IS 'text')
    )),
    compacted_chunk_json TEXT CHECK (compacted_chunk_json = '' OR json_valid(compacted_chunk_json)),
    compaction_checkpoint INTEGER NOT NULL DEFAULT 0,
    visibility TEXT NOT NULL DEFAULT 'transcript' CHECK (visibility IN (
        -- codegen:MessageVisibility:start
        'transcript', 'internal'
        -- codegen:MessageVisibility:end
    )),
    draft_version_count INTEGER NOT NULL DEFAULT 0,
    draft_status TEXT NOT NULL DEFAULT '',
    seq INTEGER NOT NULL DEFAULT 0,
    ord INTEGER NOT NULL DEFAULT 0,
    ts TEXT NOT NULL,
    reasoning_json TEXT CHECK (reasoning_json = '' OR json_valid(reasoning_json)),
    completion_report_json TEXT CHECK (completion_report_json = '' OR json_valid(completion_report_json)),
    -- Secret-screen revision; zero means unscreened.
    secret_screen_generation INTEGER NOT NULL DEFAULT 0,
    -- For an agent note, the assistant message whose tool calls it reads above.
    note_carrier_id TEXT NOT NULL DEFAULT '' CHECK (note_carrier_id = '' OR kind = 'agent_note'),
    search_visible INTEGER GENERATED ALWAYS AS (
        visibility IN (
            -- codegen:MessageVisibility.searchable:start
            'transcript'
            -- codegen:MessageVisibility.searchable:end
        ) AND (kind != 'draft' OR draft_status IN (
            -- codegen:DraftStatus.settled:start
            'committed', 'step'
            -- codegen:DraftStatus.settled:end
        ))
    ) VIRTUAL
) STRICT;

CREATE INDEX idx_messages_user_turn ON messages(session_id, ord, id)
    WHERE
    -- codegen:UserIntentMessage:start
    role IN ('user') AND visibility NOT IN ('internal') AND kind NOT IN ('workflow_boundary', 'user_continuation') AND compaction_checkpoint = 0
    -- codegen:UserIntentMessage:end
    ;
CREATE INDEX IF NOT EXISTS idx_messages_session_ts ON messages(session_id, ts);
CREATE INDEX IF NOT EXISTS idx_messages_session_ord ON messages(session_id, ord);
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_session_ord_unique
    ON messages(session_id, ord) WHERE ord > 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_session_seq_unique
    ON messages(session_id, seq) WHERE seq > 0;
CREATE INDEX IF NOT EXISTS idx_messages_workflow_run ON messages(workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_messages_author_person
    ON messages(author_person_id) WHERE author_person_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_messages_session_tool_result
    ON messages(session_id, tool_result_call_id)
    WHERE tool_result_call_id != '';
CREATE INDEX IF NOT EXISTS idx_messages_worker_job_ord ON messages(worker_job_id, ord);

-- Turn numbers are permanent source attribution identities. Removing transcript
-- rows leaves their allocation intact, so a later prompt never inherits old work.
-- source_change_brief is the JSON record of what other actors changed before
-- the turn opened, fixed at that moment so the prompt restates it unchanged.
CREATE TABLE IF NOT EXISTS session_source_turns (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    opening_message_id TEXT NOT NULL,
    turn INTEGER NOT NULL CHECK (turn > 0),
    source_change_brief TEXT CHECK (source_change_brief IS NULL OR json_valid(source_change_brief)),
    PRIMARY KEY (session_id, turn),
    UNIQUE (opening_message_id)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER allocate_session_source_turn AFTER INSERT ON messages
WHEN
-- codegen:UserIntentMessage@NEW:start
NEW.role IN ('user') AND NEW.visibility NOT IN ('internal') AND NEW.kind NOT IN ('workflow_boundary', 'user_continuation') AND NEW.compaction_checkpoint = 0
-- codegen:UserIntentMessage@NEW:end
BEGIN
    INSERT INTO session_source_turns(session_id, opening_message_id, turn)
    SELECT NEW.session_id, NEW.id, COALESCE(MAX(turn), 0) + 1
    FROM session_source_turns WHERE session_id = NEW.session_id;
END;

CREATE TABLE IF NOT EXISTS message_attachment_refs (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    blob_id TEXT NOT NULL,
    PRIMARY KEY (message_id, blob_id),
    FOREIGN KEY (project_id, blob_id)
        REFERENCES prompt_attachment_blobs(project_id, blob_id)
) STRICT, WITHOUT ROWID;

-- Active-time clock per visible user turn, keyed by its opening prompt. Written
-- on clock edges; a clock still running at boot died with its process.
-- work_ms excludes time spent waiting on a person's decision.
CREATE TABLE IF NOT EXISTS turn_clocks (
    opening_message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    active_ms INTEGER NOT NULL CHECK (active_ms >= 0),
    work_ms INTEGER NOT NULL CHECK (work_ms >= 0 AND work_ms <= active_ms),
    running_at TEXT,
    settled_at TEXT
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_turn_clocks_session ON turn_clocks(session_id);
CREATE INDEX IF NOT EXISTS idx_turn_clocks_running
    ON turn_clocks(running_at) WHERE running_at IS NOT NULL;

-- Turn load receipts: what the decision model loaded for one visible user
-- turn, with the state it read and the answers it gave. Training data, the
-- audit trail for loaded schemas and skill lookups, and the transcript's source
-- for what the engine did. opening_message_id is the user message that opened
-- the turn; tool_call_id is the model call that asked, for request, lookup and
-- lookup triggers. standing_json is the chat's standing surface after the
-- decision, which a restart restores.
CREATE TABLE IF NOT EXISTS turn_load_receipts (
    id INTEGER PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    opening_message_id TEXT REFERENCES messages(id) ON DELETE CASCADE,
    tool_call_id TEXT NOT NULL,
    trigger TEXT NOT NULL CHECK (trigger IN (
        -- values:pkg/api.TurnLoadTrigger
        'turn', 'request', 'lookup', 'tool_event', 'visibility'
    )),
    surface_id TEXT NOT NULL,
    engine TEXT NOT NULL,
    catalog_revision TEXT NOT NULL,
    state_json TEXT NOT NULL,
    decisions_json TEXT NOT NULL,
    standing_json TEXT NOT NULL CHECK (json_valid(standing_json)),
    elapsed_ms INTEGER NOT NULL CHECK (elapsed_ms >= 0),
    abstained INTEGER NOT NULL CHECK (abstained IN (0, 1)),
    reason TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_turn_load_receipts_session ON turn_load_receipts(session_id, id);
CREATE INDEX IF NOT EXISTS idx_turn_load_receipts_turn ON turn_load_receipts(opening_message_id, id);

CREATE TABLE IF NOT EXISTS message_spill_refs (
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    PRIMARY KEY (message_id, rel_path)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS compaction_spill_refs (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    PRIMARY KEY (session_id, rel_path)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS pending_compaction_spill_refs (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    PRIMARY KEY (session_id, rel_path)
) STRICT, WITHOUT ROWID;

-- Invocation receipts bind every dispatched tool call to its subsystem owner.
CREATE TABLE IF NOT EXISTS invocation_receipts (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    assistant_message_id TEXT REFERENCES messages(id) ON DELETE SET NULL,
    tool_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    contract_digest TEXT NOT NULL,
    args_digest TEXT NOT NULL,
    owner TEXT NOT NULL,
    lifecycle TEXT NOT NULL CHECK (lifecycle IN (
        -- codegen:InvocationLifecycle:start
        'read_only', 'db_transaction', 'journaled_mutation', 'durable_job', 'effect_attempt', 'ephemeral_control'
        -- codegen:InvocationLifecycle:end
    )),
    reversibility TEXT NOT NULL CHECK (reversibility IN (
        -- codegen:InvocationReversibility:start
        'reversible', 'recoverable', 'irreversible'
        -- codegen:InvocationReversibility:end
    )),
    evidence_policy TEXT NOT NULL CHECK (evidence_policy IN (
        -- codegen:InvocationEvidencePolicy:start
        'result', 'commit', 'journal', 'job', 'attempt', 'control'
        -- codegen:InvocationEvidencePolicy:end
    )),
    recovery_policy TEXT NOT NULL CHECK (recovery_policy IN (
        -- codegen:InvocationRecoveryPolicy:start
        'none', 'owner', 'journal', 'resume', 'abandon'
        -- codegen:InvocationRecoveryPolicy:end
    )),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:InvocationStatus:start
        'running', 'completed', 'rejected', 'error', 'interrupted'
        -- codegen:InvocationStatus:end
    )),
    invoked INTEGER CHECK (invoked IN (0,1)),
    evidence_kind TEXT NOT NULL DEFAULT '',
    evidence_ref TEXT NOT NULL DEFAULT '',
    owner_ref TEXT NOT NULL DEFAULT '',
    source_revision TEXT NOT NULL DEFAULT '',
    source_root_digest TEXT NOT NULL DEFAULT '',
    source_verdict TEXT NOT NULL DEFAULT '' CHECK (source_verdict IN ('',
        -- codegen:SourceVerdict:start
        'passed', 'failed', 'unverifiable'
        -- codegen:SourceVerdict:end
    )),
    isolation_code TEXT NOT NULL DEFAULT '',
    isolation_disposition TEXT NOT NULL DEFAULT '' CHECK (isolation_disposition IN ('',
        -- codegen:Disposition.recorded:start
        'retry', 'human_decision', 'control_plane'
        -- codegen:Disposition.recorded:end
    )),
    failure_code TEXT NOT NULL DEFAULT '',
    failure_class TEXT NOT NULL DEFAULT '',
    failure_retryable INTEGER NOT NULL DEFAULT 0 CHECK (failure_retryable IN (0,1)),
    failure_owner_ref TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    settled_at TEXT,
    CHECK ((isolation_code = '' AND isolation_disposition = '') OR
           (isolation_code != '' AND isolation_disposition != '')),
    CHECK (isolation_disposition IN ('',
        -- codegen:Disposition.retryable:start
        'retry'
        -- codegen:Disposition.retryable:end
    ) OR
           (status = 'rejected' AND
            failure_code = isolation_code AND
            failure_class = 'isolation_rejection' AND
            failure_retryable = 0)),
    UNIQUE (session_id, tool_call_id)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_invocation_receipts_session_started
    ON invocation_receipts(session_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_invocation_receipts_running
    ON invocation_receipts(status, started_at) WHERE status = 'running';

-- Portable programs remain children of the one real model invocation receipt.
CREATE TABLE IF NOT EXISTS invocation_programs (
    id TEXT PRIMARY KEY,
    parent_receipt_id TEXT NOT NULL UNIQUE REFERENCES invocation_receipts(id) ON DELETE CASCADE,
    root_execution_id TEXT NOT NULL UNIQUE,
    language_version INTEGER NOT NULL CHECK (language_version > 0),
    catalog_digest TEXT NOT NULL,
    source_unit_id TEXT NOT NULL,
    source_digest TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    source_exact INTEGER NOT NULL CHECK (source_exact IN (0,1)),
    plan_ref TEXT NOT NULL,
    syntax_validated INTEGER NOT NULL CHECK (syntax_validated IN (0,1)),
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:InvocationProgramState:start
        'running', 'waiting', 'completed', 'rejected', 'failed', 'interrupted'
        -- codegen:InvocationProgramState:end
    )),
    status_code INTEGER CHECK (status_code BETWEEN 0 AND 255),
    stop_code TEXT NOT NULL DEFAULT '',
    detail_ref TEXT NOT NULL DEFAULT '',
    trace_events INTEGER NOT NULL DEFAULT 0 CHECK (trace_events >= 0),
    trace_bytes INTEGER NOT NULL DEFAULT 0 CHECK (trace_bytes >= 0),
    started_at TEXT NOT NULL,
    settled_at TEXT
) STRICT;

CREATE TABLE IF NOT EXISTS invocation_program_sources (
    program_id TEXT NOT NULL REFERENCES invocation_programs(id) ON DELETE CASCADE,
    source_unit_id TEXT NOT NULL,
    source_id TEXT NOT NULL,
    revision TEXT NOT NULL,
    representation TEXT NOT NULL CHECK (representation IN (
        -- values:internal/toolcontract.SourceRepresentation
        'utf8-no-bom', 'logical-utf8-lf', 'original-encoded-bytes'
    )),
    sha256 TEXT NOT NULL,
    start_byte INTEGER NOT NULL CHECK (start_byte >= 0),
    end_byte INTEGER NOT NULL CHECK (end_byte >= start_byte),
    detail_ref TEXT NOT NULL,
    PRIMARY KEY (program_id, source_unit_id)
) STRICT, WITHOUT ROWID;

-- Static nodes describe known syntax only, never hypothetical future iterations.
CREATE TABLE IF NOT EXISTS invocation_program_nodes (
    program_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    source_unit_id TEXT NOT NULL,
    start_byte INTEGER NOT NULL CHECK (start_byte >= 0),
    end_byte INTEGER NOT NULL CHECK (end_byte >= start_byte),
    line INTEGER NOT NULL CHECK (line > 0),
    column_number INTEGER NOT NULL CHECK (column_number > 0),
    state TEXT NOT NULL DEFAULT 'not_started' CHECK (state IN (
        -- codegen:InvocationProgramNodeState:start
        'not_started', 'reached'
        -- codegen:InvocationProgramNodeState:end
    )),
    PRIMARY KEY (program_id, node_id),
    FOREIGN KEY (program_id, source_unit_id) REFERENCES invocation_program_sources(program_id, source_unit_id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Frozen operation definitions are stored once per program and referenced by digest.
CREATE TABLE IF NOT EXISTS invocation_program_definitions (
    program_id TEXT NOT NULL REFERENCES invocation_programs(id) ON DELETE CASCADE,
    definition_digest TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    owner TEXT NOT NULL,
    lifecycle TEXT NOT NULL,
    definition_json TEXT NOT NULL CHECK (json_valid(definition_json)),
    PRIMARY KEY (program_id, definition_digest)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS invocation_program_executions (
    id TEXT PRIMARY KEY,
    program_id TEXT NOT NULL,
    node_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal > 0),
    parent_execution_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    scope_json TEXT NOT NULL CHECK (json_valid(scope_json)),
    operation_id TEXT NOT NULL,
    definition_digest TEXT NOT NULL,
    arguments_representation TEXT NOT NULL CHECK (arguments_representation='operation_arguments_v1'),
    arguments_digest TEXT NOT NULL,
    reviewed_arguments_representation TEXT NOT NULL DEFAULT '' CHECK (reviewed_arguments_representation IN (
        -- codegen:ReviewedArgumentsRepresentation:start
        '', 'operation_arguments_v1'
        -- codegen:ReviewedArgumentsRepresentation:end
    )),
    reviewed_arguments_digest TEXT NOT NULL DEFAULT '',
    reviewed_arguments_ref TEXT NOT NULL DEFAULT '',
    native_command TEXT NOT NULL DEFAULT '',
    effect_mode TEXT NOT NULL DEFAULT '',
    effect_classes_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(effect_classes_json)),
    arguments_ref TEXT NOT NULL,
    canonical TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:InvocationExecutionState:start
        'prepared', 'waiting', 'running', 'completed', 'refused', 'failed', 'interrupted'
        -- codegen:InvocationExecutionState:end
    )),
    owner TEXT NOT NULL,
    lifecycle TEXT NOT NULL,
    owner_started INTEGER NOT NULL DEFAULT 0 CHECK (owner_started IN (0,1)),
    owner_invoked INTEGER NOT NULL DEFAULT 0 CHECK (owner_invoked IN (0,1)),
    status_code INTEGER CHECK (status_code BETWEEN 0 AND 255),
    stop_code TEXT NOT NULL DEFAULT '',
    host_stop_code TEXT NOT NULL DEFAULT '',
    output_publishable INTEGER NOT NULL DEFAULT 0 CHECK (output_publishable IN (0,1)),
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0,1)),
    publication_eligible INTEGER NOT NULL DEFAULT 0 CHECK (publication_eligible IN (0,1)),
    publication_basis INTEGER NOT NULL DEFAULT 0 CHECK (publication_basis IN (0,1)),
    consumer_closed INTEGER NOT NULL DEFAULT 0 CHECK (consumer_closed IN (0,1)),
    failure_handled INTEGER NOT NULL DEFAULT 0 CHECK (failure_handled IN (0,1)),
    effect_certainty TEXT NOT NULL DEFAULT 'none' CHECK (effect_certainty IN (
        -- codegen:InvocationEffectCertainty:start
        'none', 'completed', 'attempted', 'unknown'
        -- codegen:InvocationEffectCertainty:end
    )),
    evidence_kind TEXT NOT NULL DEFAULT '',
    evidence_ref TEXT NOT NULL DEFAULT '',
    owner_ref TEXT NOT NULL DEFAULT '',
    recovery_ref TEXT NOT NULL DEFAULT '',
    held_version_id TEXT NOT NULL DEFAULT '',
    accepted_revision TEXT NOT NULL DEFAULT '',
    published_revision TEXT NOT NULL DEFAULT '',
    detail_ref TEXT NOT NULL DEFAULT '',
    approval_ref TEXT NOT NULL DEFAULT '',
    job_handle TEXT NOT NULL DEFAULT '',
    conflict_path TEXT NOT NULL DEFAULT '',
    conflict_expected_revision TEXT NOT NULL DEFAULT '',
    conflict_observed_revision TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    settled_at TEXT,
    -- A native name launched as its installed program: the command and the
    -- unsupported form, counted so native coverage gaps stay visible.
    native_gap_json TEXT NOT NULL DEFAULT '' CHECK (native_gap_json = '' OR json_valid(native_gap_json)),
    -- What each statement of a sqlite3 execution read and what was missing.
    statements_json TEXT NOT NULL DEFAULT '' CHECK (statements_json = '' OR json_valid(statements_json)),
    CHECK (id != parent_execution_id),
    CHECK ((conflict_path = '') = (conflict_expected_revision = '') AND (conflict_path = '') = (conflict_observed_revision = '')),
    UNIQUE (program_id, id),
    UNIQUE (program_id, ordinal),
    FOREIGN KEY (program_id, node_id) REFERENCES invocation_program_nodes(program_id, node_id) ON DELETE CASCADE,
    FOREIGN KEY (program_id, definition_digest) REFERENCES invocation_program_definitions(program_id, definition_digest) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_invocation_program_executions_program_started
    ON invocation_program_executions(program_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_invocation_program_executions_running
    ON invocation_program_executions(state, program_id) WHERE state IN (
        -- codegen:InvocationExecutionState.active:start
        'prepared', 'waiting', 'running'
        -- codegen:InvocationExecutionState.active:end
    );

CREATE TABLE IF NOT EXISTS invocation_program_outputs (
    id TEXT PRIMARY KEY,
    program_id TEXT NOT NULL REFERENCES invocation_programs(id) ON DELETE CASCADE,
    execution_id TEXT,
    stream TEXT NOT NULL CHECK (stream IN (
        -- codegen:InvocationOutputStream:start
        'stdout', 'stderr', 'effects', 'detail', 'source', 'arguments'
        -- codegen:InvocationOutputStream:end
    )),
    reference TEXT NOT NULL,
    retention_claim_id TEXT NOT NULL UNIQUE,
    initiating_claim_id TEXT NOT NULL,
    blob_json TEXT NOT NULL CHECK (json_valid(blob_json)),
    complete INTEGER NOT NULL CHECK (complete IN (0,1)),
    redacted INTEGER NOT NULL CHECK (redacted IN (0,1)),
    mappings_json TEXT NOT NULL CHECK (json_valid(mappings_json)),
    preview TEXT NOT NULL DEFAULT '',
    preview_truncated INTEGER NOT NULL DEFAULT 0 CHECK (preview_truncated IN (0,1)),
    tail_preview TEXT NOT NULL DEFAULT '',
    line_count INTEGER CHECK (line_count IS NULL OR line_count >= 0),
    created_at TEXT NOT NULL,
    inline_digest TEXT NOT NULL DEFAULT '' CHECK (length(inline_digest) IN (0,64)),
    inline_body BLOB CHECK (inline_body IS NULL OR (stream='arguments' AND length(inline_body)<=16384 AND blob_json='{}' AND length(inline_digest)=64)),
    blob_id TEXT CHECK (blob_id IS NULL OR blob_id <> ''),
    state TEXT NOT NULL DEFAULT 'present' CHECK (state IN (
        -- values:internal/outputspace.State
        'present', 'released', 'releasing'
    )),
    -- What the text and its published copy take on disk.
    retained_bytes INTEGER NOT NULL DEFAULT 0 CHECK (retained_bytes >= 0),
    CHECK (state <> 'released' OR retained_bytes = 0),
    FOREIGN KEY (program_id, execution_id) REFERENCES invocation_program_executions(program_id, id) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_invocation_program_outputs_program ON invocation_program_outputs(program_id, id);
CREATE INDEX IF NOT EXISTS idx_invocation_program_outputs_execution ON invocation_program_outputs(execution_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_invocation_program_outputs_reference ON invocation_program_outputs(program_id,reference);
CREATE INDEX IF NOT EXISTS idx_invocation_program_outputs_blob_id
    ON invocation_program_outputs(blob_id);

-- Only source-owner-confirmed delivered pages become observation records.
CREATE TABLE IF NOT EXISTS invocation_program_deliveries (
    id TEXT PRIMARY KEY,
    output_id TEXT NOT NULL REFERENCES invocation_program_outputs(id) ON DELETE CASCADE,
    response_id TEXT NOT NULL,
    delivery_id TEXT NOT NULL,
    start_byte INTEGER NOT NULL CHECK (start_byte >= 0),
    end_byte INTEGER NOT NULL CHECK (end_byte >= start_byte),
    source_owner_ref TEXT NOT NULL,
    mappings_json TEXT NOT NULL CHECK (json_valid(mappings_json)),
    created_at TEXT NOT NULL,
    UNIQUE (output_id, response_id, delivery_id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_invocation_program_deliveries_output ON invocation_program_deliveries(output_id);

-- What each execution captured before preparing an effect: accepted document
-- revisions, published disk identities, absence preconditions and the disk
-- identity declared to an external launch. Never a conversational read base.
-- Rows hold the newest pins; full runs move into pin segments.
CREATE TABLE IF NOT EXISTS invocation_program_revision_pins (
    program_id TEXT NOT NULL,
    execution_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    role TEXT NOT NULL CHECK (role IN (
        -- values:internal/toolcontract.ExecutionRevisionRole
        'source', 'destination'
    )),
    mode TEXT NOT NULL CHECK (mode IN (
        -- values:internal/toolcontract.ExecutionRevisionMode
        'accepted_document', 'published_disk', 'absent'
    )),
    basis TEXT NOT NULL CHECK (basis IN (
        -- values:internal/toolcontract.ExecutionRevisionBasis
        'captured', 'declared_at_launch'
    )),
    root_id TEXT NOT NULL,
    path TEXT NOT NULL,
    document_id TEXT NOT NULL,
    document_revision INTEGER NOT NULL CHECK (document_revision >= 0),
    disk_sha256 TEXT NOT NULL,
    representation TEXT NOT NULL,
    content_sha256 TEXT NOT NULL,
    content_bytes INTEGER NOT NULL CHECK (content_bytes >= 0),
    captured_at TEXT NOT NULL,
    PRIMARY KEY (execution_id, ordinal),
    FOREIGN KEY (program_id, execution_id) REFERENCES invocation_program_executions(program_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Sealed runs of an execution's pins: revisionPinSegment consecutive pins as
-- gzip-compressed JSON with the SHA-256 of the exact uncompressed body.
CREATE TABLE IF NOT EXISTS invocation_program_revision_pin_segments (
    program_id TEXT NOT NULL,
    execution_id TEXT NOT NULL,
    first_ordinal INTEGER NOT NULL CHECK (first_ordinal >= 0),
    pin_count INTEGER NOT NULL CHECK (pin_count > 0),
    encoding TEXT NOT NULL CHECK (encoding IN (
        -- codegen:RevisionPinEncoding:start
        'gzip-json-v1'
        -- codegen:RevisionPinEncoding:end
    )),
    body BLOB NOT NULL,
    body_sha256 TEXT NOT NULL CHECK (length(body_sha256) = 64),
    PRIMARY KEY (execution_id, first_ordinal),
    FOREIGN KEY (program_id, execution_id) REFERENCES invocation_program_executions(program_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Superseded coordinator draft bodies keyed by stable slot id.
CREATE TABLE IF NOT EXISTS draft_versions (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    slot_id TEXT NOT NULL,
    version_index INTEGER NOT NULL,
    body TEXT NOT NULL,
    outcome_code TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (session_id, slot_id, version_index)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_draft_versions_session_slot ON draft_versions(session_id, slot_id);

-- Worker jobs outlive session transcripts but remain project-scoped.
CREATE TABLE IF NOT EXISTS worker_jobs (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    workspace_root_id TEXT REFERENCES project_roots(id) ON DELETE SET NULL,
    workspace_path TEXT NOT NULL DEFAULT '',
    workspace_key TEXT NOT NULL DEFAULT '',
    delegation_id TEXT,
    leg_id TEXT,
    parent_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    source_tool_call_id TEXT NOT NULL DEFAULT '',
    source_args_digest TEXT NOT NULL DEFAULT '',
    child_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    workflow_run_id TEXT,
    workflow_phase TEXT NOT NULL DEFAULT '',
    workflow_work_id TEXT NOT NULL DEFAULT '',
    execution_target TEXT NOT NULL DEFAULT 'local' CHECK (
        execution_target IN (
        -- values:pkg/api.ExecutionTarget
        'local', 'runner'
    )
    ),
    runner_id TEXT,
    claimed_by TEXT,
    claim_token TEXT,
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    heartbeat_at TEXT,
    lease_expires_at TEXT,
    agent_type TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (
        status IN (
            -- codegen:WorkerStatus:start
            'pending', 'running', 'waiting', 'complete', 'failed', 'canceled', 'held'
            -- codegen:WorkerStatus:end
        )
    ),
    spawn_reason TEXT CHECK (
        spawn_reason IS NULL OR spawn_reason IN (
        -- values:pkg/api.SpawnReason
        'initial', 'retry', 'human_request', 'closeout'
    )
    ),
    prompt TEXT NOT NULL,
    brief TEXT NOT NULL,
    files_json TEXT CHECK (files_json = '' OR json_valid(files_json)),
    scope_json TEXT CHECK (scope_json = '' OR json_valid(scope_json)),
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    error TEXT,
    failure_json TEXT CHECK (failure_json = '' OR json_valid(failure_json)),
    created_at TEXT NOT NULL,
    started_at TEXT,
    completed_at TEXT,
    workspace_baseline_id TEXT REFERENCES worker_baselines(id),
    workspace_overlay_id TEXT REFERENCES worker_baselines(id),
    workspace_relpath TEXT,
    merge_status TEXT,
    overlay_id TEXT,
    max_tool_loops INTEGER,
    -- The worker's unanswered request for a higher ceiling; '' when none is open.
    budget_request_json TEXT NOT NULL DEFAULT '' CHECK (
        budget_request_json = '' OR json_valid(budget_request_json)
    ),
    tool_loops_used INTEGER,
    tool_calls_used INTEGER,
    cancel_requested_at TEXT,
    merge_claim_token TEXT,
    merge_heartbeat_at TEXT,
    merge_lease_expires_at TEXT,
    -- What a held job waits for; '' exactly when the job is not held.
    hold_reason TEXT NOT NULL DEFAULT '' CHECK (hold_reason IN ('',
        -- values:internal/workerstate.HoldReason
        'pause', 'decision'
    )) CHECK ((hold_reason != '') = (status = 'held')),
    -- Whether a read-only job requires its own isolated workspace view at claim.
    isolated_workspace INTEGER NOT NULL DEFAULT 0 CHECK (isolated_workspace IN (0, 1)),
    workspace_roots_json TEXT NOT NULL DEFAULT '' CHECK (
        workspace_roots_json = '' OR json_valid(workspace_roots_json)
    )
) STRICT;

CREATE INDEX idx_worker_jobs_cancellation ON worker_jobs(status, lease_expires_at)
    WHERE cancel_requested_at IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_worker_jobs_baseline ON worker_jobs(workspace_baseline_id);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_overlay ON worker_jobs(workspace_overlay_id);

CREATE INDEX IF NOT EXISTS idx_worker_jobs_project_status ON worker_jobs(project_id, status);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_workspace_root ON worker_jobs(workspace_root_id);
CREATE INDEX idx_worker_jobs_workspace_key ON worker_jobs(workspace_key, created_at, id);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_parent_session ON worker_jobs(parent_session_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_workflow ON worker_jobs(workflow_run_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_child_session_created
    ON worker_jobs(child_session_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_worker_jobs_source_tool_call
    ON worker_jobs(parent_session_id, source_tool_call_id, source_args_digest)
    WHERE parent_session_id IS NOT NULL AND source_tool_call_id != '';
CREATE INDEX IF NOT EXISTS idx_worker_jobs_claim
    ON worker_jobs(status, execution_target, project_id, created_at);
CREATE INDEX IF NOT EXISTS idx_worker_jobs_lease
    ON worker_jobs(status, lease_expires_at);
-- Undecided overlays awaiting a decision restore their drafts at startup.
CREATE INDEX IF NOT EXISTS idx_worker_jobs_pending_overlay
    ON worker_jobs(created_at, id) WHERE merge_status = 'pending';

-- Landable worker overlays are ended write workers with a folder and pending changes
-- (including shelved changes, which can still be landed).
CREATE VIEW IF NOT EXISTS landable_worker_overlays AS
SELECT id, project_id, parent_session_id, COALESCE(workspace_relpath, '') AS workspace_relpath, created_at
FROM worker_jobs
WHERE status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
)
  AND json_valid(scope_json)
  AND json_type(scope_json, '$.mode') = 'text'
  AND json_extract(scope_json, '$.mode') = 'write'
  AND TRIM(COALESCE(workspace_relpath, '')) != ''
  AND merge_status = 'pending';

-- Undecided worker overlays are landable overlays with no disposition yet deciding them.
CREATE VIEW IF NOT EXISTS undecided_worker_overlays AS
SELECT l.id, l.project_id, l.parent_session_id, l.workspace_relpath, l.created_at
FROM landable_worker_overlays l
WHERE NOT EXISTS (
    SELECT 1
    FROM worker_results r
    JOIN worker_result_dispositions d ON d.result_id = r.id
    WHERE r.worker_job_id = l.id
      AND COALESCE(d.change_state, '') != ''
);

-- Durable waits are the source of truth for a parked agent turn. The partial
-- unique index makes replacing a wait atomic and recovery unambiguous.
CREATE TABLE IF NOT EXISTS wait_leases (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    worker_job_id TEXT REFERENCES worker_jobs(id) ON DELETE CASCADE,
    root_session_id TEXT NOT NULL DEFAULT '',
    tool_call_id TEXT NOT NULL,
    project_dir TEXT NOT NULL DEFAULT '',
    profile_id TEXT NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:WaitLeaseStatus:start
        'armed', 'resolved', 'timed_out', 'interrupted', 'canceled'
        -- codegen:WaitLeaseStatus:end
    )
    ),
    deadline_at TEXT,
    -- A completion wait ends only on its conditions; a deadline is its backstop.
    until_complete INTEGER NOT NULL CHECK (until_complete IN (0, 1)),
    conditions_json TEXT NOT NULL CHECK (json_valid(conditions_json)),
    loopback_ports_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(loopback_ports_json)),
    winner_json TEXT CHECK (winner_json = '' OR json_valid(winner_json)),
    reason TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    resolved_at TEXT,
    resume_delivered_at TEXT
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_wait_leases_one_armed_session
    ON wait_leases(session_id) WHERE status = 'armed';
CREATE INDEX IF NOT EXISTS idx_wait_leases_deadline
    ON wait_leases(status, deadline_at);
CREATE INDEX IF NOT EXISTS idx_wait_leases_session
    ON wait_leases(session_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_wait_leases_project
    ON wait_leases(project_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_wait_leases_worker
    ON wait_leases(worker_job_id, created_at, id)
    WHERE worker_job_id IS NOT NULL;

-- Every claim is an immutable worker attempt. A retry closes one attempt and
-- returns the semantic job to pending; it does not rewrite attempt history.
CREATE TABLE IF NOT EXISTS worker_attempts (
    id TEXT PRIMARY KEY,
    worker_job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    attempt INTEGER NOT NULL CHECK (attempt > 0),
    claim_token TEXT NOT NULL UNIQUE,
    claimed_by TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:WorkerAttemptStatus:start
        'running', 'succeeded', 'suspended', 'retryable_failed', 'terminal_failed', 'interrupted', 'canceled'
        -- codegen:WorkerAttemptStatus:end
    )
    ),
    error TEXT NOT NULL DEFAULT '',
    failure_json TEXT CHECK (failure_json = '' OR json_valid(failure_json)),
    started_at TEXT NOT NULL,
    completed_at TEXT,
    UNIQUE (worker_job_id, attempt)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_worker_attempts_job
    ON worker_attempts(worker_job_id, attempt);
CREATE INDEX IF NOT EXISTS idx_worker_attempts_running
    ON worker_attempts(status, started_at) WHERE status = 'running';

-- Terminal semantic output is immutable and distinct from the worker_jobs head.
CREATE TABLE IF NOT EXISTS worker_results (
    id TEXT PRIMARY KEY,
    worker_job_id TEXT NOT NULL UNIQUE REFERENCES worker_jobs(id) ON DELETE CASCADE,
    worker_attempt_id TEXT REFERENCES worker_attempts(id) ON DELETE SET NULL,
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:WorkerStatus.terminal:start
        'complete', 'failed', 'canceled'
        -- codegen:WorkerStatus.terminal:end
    )),
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    error TEXT NOT NULL DEFAULT '',
    failure_json TEXT CHECK (failure_json = '' OR json_valid(failure_json)),
    created_at TEXT NOT NULL,
    delivered_at TEXT
) STRICT;

CREATE INDEX IF NOT EXISTS idx_worker_results_created
    ON worker_results(created_at, worker_job_id);
CREATE INDEX IF NOT EXISTS idx_worker_results_attempt
    ON worker_results(worker_attempt_id);

CREATE TABLE IF NOT EXISTS worker_decisions (
    child_session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    decision_json TEXT NOT NULL CHECK (decision_json = '' OR json_valid(decision_json)),
    created_at TEXT NOT NULL,
    id TEXT NOT NULL DEFAULT '',
    delivered_at TEXT
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_worker_decisions_job
    ON worker_decisions(job_id);

-- Current deliverable outcome of each terminal or decision-held worker job.
-- Missing outcome rows keep outcome_id NULL so readers surface that job as damaged.
CREATE VIEW IF NOT EXISTS worker_current_outcomes AS
SELECT
    wj.id AS worker_job_id,
    wj.project_id,
    COALESCE(wj.parent_session_id, '') AS parent_session_id,
    'result' AS outcome_kind,
    wr.id AS outcome_id,
    wr.delivered_at AS delivered_at,
    wj.completed_at,
    wj.created_at
FROM worker_jobs wj
LEFT JOIN worker_results wr ON wr.worker_job_id = wj.id
WHERE wj.status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
)
UNION ALL
SELECT
    wj.id AS worker_job_id,
    wj.project_id,
    COALESCE(wj.parent_session_id, '') AS parent_session_id,
    'decision' AS outcome_kind,
    wd.id AS outcome_id,
    wd.delivered_at AS delivered_at,
    wj.completed_at,
    wj.created_at
FROM worker_jobs wj
LEFT JOIN worker_decisions wd ON wd.job_id = wj.id
WHERE wj.status = 'held'
  AND wj.hold_reason = 'decision';

-- Inter-agent call path reservations.
CREATE TABLE IF NOT EXISTS call_reservations (
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    agent TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (root_id, path, agent)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_call_reservations_session ON call_reservations(session_id);

-- Code scan jobs and results.
CREATE TABLE IF NOT EXISTS code_scans (
    id TEXT PRIMARY KEY,
    canonical_path TEXT NOT NULL,
    categories_json TEXT NOT NULL CHECK (categories_json = '' OR json_valid(categories_json)),
    scanner_id TEXT,
    claimed_by TEXT,
    claim_token TEXT,
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    heartbeat_at TEXT,
    lease_expires_at TEXT,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (
        status IN (
        -- codegen:CodeScanStatus:start
        'pending', 'running', 'complete', 'failed', 'timed_out', 'canceled', 'superseded'
        -- codegen:CodeScanStatus:end
    )
    ),
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    created_at TEXT NOT NULL,
    delegation_id TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    source_snapshot_id TEXT NOT NULL DEFAULT '',
    replacement_scan_id TEXT NOT NULL DEFAULT '',
    trigger TEXT NOT NULL DEFAULT 'manual',
    completed_at TEXT,
    paths_json TEXT NOT NULL DEFAULT '[]' CHECK (paths_json = '' OR json_valid(paths_json)),
    -- Snapshot identity stays separate while source capture is pending.
    reuse_key TEXT NOT NULL,
    error TEXT,
    guidance_json TEXT CHECK (guidance_json = '' OR json_valid(guidance_json)),
    ingest_json TEXT CHECK (ingest_json = '' OR json_valid(ingest_json)),
    runtime_json TEXT NOT NULL DEFAULT '' CHECK (runtime_json = '' OR json_valid(runtime_json)),
    -- Chunked execution progress while running; the record of a resumed scan.
    progress_json TEXT NOT NULL DEFAULT '' CHECK (progress_json = '' OR json_valid(progress_json)),
    -- What a path-scoped scan changed against its base, as ScanDelta JSON.
    delta_json TEXT NOT NULL DEFAULT '',
    started_at TEXT,
    long_running_at TEXT
) STRICT;

CREATE INDEX IF NOT EXISTS idx_code_scans_path ON code_scans(canonical_path, created_at DESC, id DESC);
CREATE INDEX idx_code_scans_path_id ON code_scans(canonical_path, id);
CREATE INDEX IF NOT EXISTS idx_code_scans_path_engine ON code_scans(canonical_path, COALESCE(scanner_id, ''), created_at, id);
CREATE INDEX IF NOT EXISTS idx_code_scans_path_status ON code_scans(canonical_path, status, created_at, id);
CREATE INDEX IF NOT EXISTS idx_code_scans_inflight ON code_scans(
    delegation_id, canonical_path, source_snapshot_id, scanner_id, status
);
CREATE INDEX IF NOT EXISTS idx_code_scans_status_created ON code_scans(status, created_at);
CREATE INDEX IF NOT EXISTS idx_code_scans_lease ON code_scans(status, lease_expires_at);
CREATE INDEX IF NOT EXISTS idx_code_scans_source_snapshot
    ON code_scans(source_snapshot_id) WHERE source_snapshot_id != '';

-- Workflow bindings track reusable scan evidence and terminal delivery.
CREATE TABLE IF NOT EXISTS workflow_scan_bindings (
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    scan_id TEXT NOT NULL REFERENCES code_scans(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    terminal_notified_at TEXT,
    PRIMARY KEY (workflow_run_id, scan_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_workflow_scan_bindings_scan
    ON workflow_scan_bindings(scan_id, workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_workflow_scan_bindings_terminal_pending
    ON workflow_scan_bindings(scan_id, workflow_run_id)
    WHERE terminal_notified_at IS NULL;

CREATE TABLE IF NOT EXISTS session_scan_bindings (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    scan_id TEXT NOT NULL REFERENCES code_scans(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (session_id, scan_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_session_scan_bindings_scan
    ON session_scan_bindings(scan_id, session_id);

-- One security evaluation over an immutable source snapshot.
CREATE TABLE IF NOT EXISTS security_assessments (
    id TEXT PRIMARY KEY,
    canonical_path TEXT NOT NULL,
    source_snapshot_id TEXT NOT NULL,
    required_scanners_json TEXT NOT NULL CHECK (json_valid(required_scanners_json)),
    is_complete INTEGER NOT NULL DEFAULT 0 CHECK (is_complete IN (0, 1)),
    target_kind TEXT NOT NULL CHECK (target_kind IN (
        -- values:pkg/api.ScanTargetKind
        'full', 'paths'
    )),
    target_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(target_paths_json)),
    deleted_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(deleted_paths_json)),
    trigger TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_security_assessments_path_created
    ON security_assessments(canonical_path, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_security_assessments_complete
    ON security_assessments(canonical_path, created_at DESC, id DESC) WHERE is_complete = 1;
CREATE INDEX IF NOT EXISTS idx_security_assessments_snapshot
    ON security_assessments(source_snapshot_id, created_at DESC);

-- Compatible executions may satisfy multiple assessments.
CREATE TABLE IF NOT EXISTS assessment_scan_bindings (
    assessment_id TEXT NOT NULL REFERENCES security_assessments(id) ON DELETE CASCADE,
    scan_id TEXT NOT NULL REFERENCES code_scans(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (assessment_id, scan_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_assessment_scan_bindings_scan
    ON assessment_scan_bindings(scan_id, assessment_id);

-- Scanners read all admitted files at one generation; the pass id is the assessment id.
-- Scanners join until started_at is set, after earlier scanner work finishes.
CREATE TABLE IF NOT EXISTS security_full_passes (
    id TEXT PRIMARY KEY,
    canonical_path TEXT NOT NULL,
    scanners_json TEXT NOT NULL CHECK (json_valid(scanners_json)),
    trigger TEXT NOT NULL,
    requested_at TEXT NOT NULL,
    started_at TEXT NOT NULL DEFAULT '',
    required_roots_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(required_roots_json)),
    start_order INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE IF NOT EXISTS scan_pass_root_proofs (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    incarnation TEXT NOT NULL DEFAULT '',
    operation TEXT NOT NULL DEFAULT 'scan_totals_for_pass',
    result_digest TEXT NOT NULL DEFAULT '',
    inventory_revision TEXT NOT NULL DEFAULT '',
    audience TEXT NOT NULL DEFAULT '',
    complete INTEGER NOT NULL CHECK (complete IN (0, 1)),
    withheld INTEGER NOT NULL DEFAULT 0 CHECK (withheld IN (0, 1)),
    proof_digest TEXT NOT NULL DEFAULT '',
    recorded_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, root_id, audience)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_security_full_passes_path
    ON security_full_passes(canonical_path, requested_at DESC, id DESC);

-- Fixed folders of each full pass, guarded against malformed JSON. Passes
-- stored without required_roots_json entries belong to their own canonical_path.
CREATE VIEW IF NOT EXISTS security_full_pass_folders AS
SELECT p.id AS pass_id, p.canonical_path AS canonical_path
FROM security_full_passes AS p
WHERE p.required_roots_json = '[]'
UNION ALL
SELECT p.id AS pass_id,
       CAST(json_extract(rr.value, '$.canonical_path') AS TEXT) AS canonical_path
FROM security_full_passes AS p,
     json_each(CASE WHEN json_valid(p.required_roots_json) AND json_type(p.required_roots_json) = 'array' THEN p.required_roots_json ELSE '[]' END) AS rr
WHERE p.required_roots_json != '[]'
  AND rr.type = 'object'
  AND CAST(COALESCE(json_extract(rr.value, '$.canonical_path'), '') AS TEXT) != '';

-- Pending requesters inherit the scan bindings when the pass starts.
CREATE TABLE IF NOT EXISTS full_pass_session_bindings (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_full_pass_session_bindings_session
    ON full_pass_session_bindings(session_id, pass_id);

CREATE TABLE IF NOT EXISTS full_pass_workflow_bindings (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, workflow_run_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_full_pass_workflow_bindings_run
    ON full_pass_workflow_bindings(workflow_run_id, pass_id);

CREATE TABLE IF NOT EXISTS full_pass_workflow_entry_bindings (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    workflow_entry_id INTEGER NOT NULL CHECK (workflow_entry_id > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, workflow_run_id, workflow_entry_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_full_pass_workflow_entry_bindings_entry
    ON full_pass_workflow_entry_bindings(workflow_run_id, workflow_entry_id, pass_id);

-- Run facts freeze execution inputs and outcomes.
CREATE TABLE IF NOT EXISTS scan_run_facts (
    scan_id TEXT PRIMARY KEY REFERENCES code_scans(id) ON DELETE CASCADE,
    base_snapshot_id TEXT NOT NULL DEFAULT '',
    assessment_id TEXT NOT NULL REFERENCES security_assessments(id) ON DELETE CASCADE,
    target_kind TEXT NOT NULL CHECK (target_kind IN (
        -- values:pkg/api.ScanTargetKind
        'full', 'paths'
    )),
    target_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(target_paths_json)),
    deleted_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(deleted_paths_json)),
    execution_manifest_json TEXT NOT NULL CHECK (json_valid(execution_manifest_json)),
    execution_fingerprint TEXT NOT NULL,
    fingerprint_scheme TEXT NOT NULL,
    source_capture_quality TEXT NOT NULL DEFAULT '',
    source_admission_mode TEXT NOT NULL DEFAULT '',
    coverage_status TEXT NOT NULL DEFAULT '',
    failure_code TEXT NOT NULL DEFAULT '',
    finding_set_id TEXT NOT NULL DEFAULT '',
    worker_source_json TEXT NOT NULL DEFAULT '' CHECK (worker_source_json = '' OR json_type(worker_source_json) = 'object')
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_scan_run_facts_assessment
    ON scan_run_facts(assessment_id, scan_id);
CREATE INDEX IF NOT EXISTS idx_scan_run_facts_finding_set
    ON scan_run_facts(finding_set_id) WHERE finding_set_id != '';

-- Incremental finding sets carry compatible results outside their path scope.
CREATE TABLE IF NOT EXISTS scan_finding_sets (
    id TEXT PRIMARY KEY,
    scan_id TEXT NOT NULL UNIQUE REFERENCES code_scans(id) ON DELETE CASCADE,
    base_set_id TEXT REFERENCES scan_finding_sets(id) ON DELETE SET NULL,
    canonical_path TEXT NOT NULL,
    scanner_id TEXT NOT NULL,
    source_snapshot_id TEXT NOT NULL,
    execution_fingerprint TEXT NOT NULL,
    fingerprint_scheme TEXT NOT NULL,
    coverage_status TEXT NOT NULL CHECK (coverage_status IN (
        -- codegen:ScanCoverageStatus:start
        'complete', 'bounded', 'partial', 'unavailable'
        -- codegen:ScanCoverageStatus:end
    )),
    warnings_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(warnings_json)),
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_scan_finding_sets_current
    ON scan_finding_sets(canonical_path, scanner_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_scan_finding_sets_snapshot
    ON scan_finding_sets(source_snapshot_id, scanner_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_scan_finding_sets_base
    ON scan_finding_sets(base_set_id);

CREATE TABLE IF NOT EXISTS scan_finding_entries (
    finding_set_id TEXT NOT NULL REFERENCES scan_finding_sets(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL,
    finding_json TEXT NOT NULL CHECK (json_valid(finding_json)),
    PRIMARY KEY (finding_set_id, ordinal)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS scan_summaries (
    scan_id TEXT PRIMARY KEY REFERENCES code_scans(id) ON DELETE CASCADE,
    list_json TEXT NOT NULL CHECK (json_valid(list_json)),
    summary_json TEXT NOT NULL CHECK (json_valid(summary_json))
) STRICT, WITHOUT ROWID;

-- Rebuildable presentation projections never participate in scan authority.
CREATE TABLE IF NOT EXISTS scan_finding_rollups (
    finding_set_id TEXT PRIMARY KEY REFERENCES scan_finding_sets(id) ON DELETE CASCADE,
    rollup_json TEXT NOT NULL CHECK (json_valid(rollup_json))
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS assessment_finding_rollups (
    assessment_id TEXT PRIMARY KEY REFERENCES security_assessments(id) ON DELETE CASCADE,
    member_signature TEXT NOT NULL,
    rollup_json TEXT NOT NULL CHECK (json_valid(rollup_json))
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS scan_comparisons (
    old_set_id TEXT NOT NULL REFERENCES scan_finding_sets(id) ON DELETE CASCADE,
    new_set_id TEXT NOT NULL REFERENCES scan_finding_sets(id) ON DELETE CASCADE,
    response_json TEXT NOT NULL CHECK (json_valid(response_json)),
    board_json TEXT NOT NULL CHECK (json_valid(board_json)),
    PRIMARY KEY (old_set_id, new_set_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_scan_comparisons_new_set ON scan_comparisons(new_set_id);

CREATE TABLE IF NOT EXISTS code_scan_page_ordinals (
    ordinal INTEGER PRIMARY KEY AUTOINCREMENT,
    scan_id TEXT NOT NULL UNIQUE REFERENCES code_scans(id) ON DELETE CASCADE
) STRICT;

-- Deduplicate non-landed scans by immutable execution identity.
CREATE UNIQUE INDEX IF NOT EXISTS idx_code_scans_dedup_inflight
    ON code_scans(canonical_path, scanner_id, source_snapshot_id, reuse_key)
    WHERE status IN (
        -- codegen:CodeScanStatus.active:start
        'pending', 'running'
        -- codegen:CodeScanStatus.active:end
    ) AND delegation_id = ''
      AND scanner_id IS NOT NULL AND scanner_id != ''
      AND trigger != 'landed_change';

-- One committed worker generation and its atomic scan obligation.
-- changed_paths_json retains attribution; code_scans.paths_json is the engine target.
CREATE TABLE IF NOT EXISTS landed_changes (
    id TEXT PRIMARY KEY,
    worker_job_id TEXT NOT NULL UNIQUE REFERENCES worker_jobs(id) ON DELETE CASCADE,
    canonical_path TEXT NOT NULL,
    delegation_id TEXT NOT NULL DEFAULT '',
    workflow_run_id TEXT NOT NULL DEFAULT '',
    changed_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (changed_paths_json = '' OR json_valid(changed_paths_json)),
    deleted_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (deleted_paths_json = '' OR json_valid(deleted_paths_json)),
    scan_required INTEGER NOT NULL DEFAULT 0 CHECK (scan_required IN (0, 1)),
    scan_id TEXT UNIQUE REFERENCES code_scans(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL,
    -- When a rewind removed the turn that landed the change and took its files
    -- back. The landing stays on record; it is current only while this is null.
    undone_at TEXT
) STRICT;

CREATE INDEX IF NOT EXISTS idx_landed_changes_delegation_created
    ON landed_changes(delegation_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_landed_changes_path_created
    ON landed_changes(canonical_path, created_at DESC);

CREATE TABLE IF NOT EXISTS workflow_run_manifests (
    run_id TEXT PRIMARY KEY REFERENCES workflow_runs(id) ON DELETE CASCADE,
    manifest_yaml TEXT NOT NULL CHECK (length(manifest_yaml) > 0)
) STRICT, WITHOUT ROWID;

-- Workflows attached to sessions.
CREATE TABLE IF NOT EXISTS session_workflows (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    workflow_id TEXT NOT NULL,
    version TEXT NOT NULL,
    manifest_yaml TEXT NOT NULL,
    effective_summary_json TEXT NOT NULL DEFAULT '{}' CHECK (effective_summary_json = '' OR json_valid(effective_summary_json)),
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL CHECK (created_by IN (
        -- values:internal/workflow/drafts.Actor
        'user', 'coordinator'
    )),
    created_by_person_id TEXT REFERENCES people(id),
    authored_yaml TEXT NOT NULL DEFAULT '',
    CHECK ((created_by = 'user') = (created_by_person_id IS NOT NULL)),
    PRIMARY KEY (session_id, workflow_id, version)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_session_workflows_session ON session_workflows(session_id);
CREATE INDEX IF NOT EXISTS idx_session_workflows_created_by_person
    ON session_workflows(created_by_person_id) WHERE created_by_person_id IS NOT NULL;

-- Per-session scaffold vars.
CREATE TABLE IF NOT EXISTS session_workflow_scaffold (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    vars_json TEXT NOT NULL DEFAULT '{}' CHECK (vars_json = '' OR json_valid(vars_json)),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Human checkpoints for approvals.
CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_id_project ON sessions(id, project_id);

CREATE TABLE IF NOT EXISTS checkpoints (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    project_dir TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL CHECK (
        kind IN (
        -- values:pkg/api.CheckpointKind
        'tool_approval', 'content_apply'
    )
    ),
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:CheckpointStatus:start
        'pending', 'approved', 'rejected', 'expired', 'canceled'
        -- codegen:CheckpointStatus:end
    )
    ),
    type TEXT NOT NULL DEFAULT 'approve',
    title TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    path TEXT NOT NULL DEFAULT '',
    args_json TEXT CHECK (args_json = '' OR json_valid(args_json)),
    files_json TEXT CHECK (files_json = '' OR json_valid(files_json)),
    payload_json TEXT CHECK (payload_json = '' OR json_valid(payload_json)),
    result_json TEXT CHECK (result_json = '' OR json_valid(result_json)),
    created_at TEXT NOT NULL,
    resolved_at TEXT,
    -- Same vocabulary as authz_events.resolved_by.
    resolved_by TEXT CHECK (resolved_by IN (
        -- codegen:ResolvedBy.resolves_checkpoint:start
        'human', 'expiry', 'user_stop', 'host_stop', 'policy'
        -- codegen:ResolvedBy.resolves_checkpoint:end
    )),
    -- A person answers or stops a checkpoint; expiry, a host stop, and policy name nobody.
    resolved_by_person_id TEXT REFERENCES people(id),
    project_id TEXT NOT NULL CHECK (project_id <> ''),
    -- Lossless native authority; the JSON columns hold only its screened display.
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN (
        -- codegen:AuthorityFormat:start
        '', 'native_approval_authority_v1'
        -- codegen:AuthorityFormat:end
    )),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    -- The person's resolution carries direction for the agent: decision
    -- comments or content-apply guidance. The host writes it on resolution.
    carries_guidance INTEGER NOT NULL DEFAULT 0 CHECK (carries_guidance IN (0, 1)),
    CHECK (
        (resolved_by IS NULL AND resolved_by_person_id IS NULL)
        OR (resolved_by IN (
            -- codegen:ResolvedBy.nobody:start
            'expiry', 'host_stop', 'policy'
            -- codegen:ResolvedBy.nobody:end
        ) AND resolved_by_person_id IS NULL)
        OR (resolved_by IN (
            -- codegen:ResolvedBy.person:start
            'human', 'user_stop'
            -- codegen:ResolvedBy.person:end
        ) AND resolved_by_person_id IS NOT NULL)
    ),
    FOREIGN KEY (session_id, project_id) REFERENCES sessions(id, project_id) ON DELETE CASCADE
) STRICT;

-- Resolution order follows committed decisions, independent of wall-clock ties.
CREATE TABLE IF NOT EXISTS checkpoint_resolution_ordinals (
    ordinal INTEGER PRIMARY KEY AUTOINCREMENT,
    checkpoint_id TEXT NOT NULL UNIQUE REFERENCES checkpoints(id) ON DELETE CASCADE
) STRICT;

CREATE TRIGGER checkpoint_resolution_insert AFTER INSERT ON checkpoints
WHEN NEW.status != 'pending'
BEGIN
    INSERT INTO checkpoint_resolution_ordinals(checkpoint_id) VALUES (NEW.id);
END;

CREATE TRIGGER checkpoint_resolution_update AFTER UPDATE OF status, resolved_at ON checkpoints
WHEN NEW.status != 'pending'
  AND (OLD.status IS NOT NEW.status OR OLD.resolved_at IS NOT NEW.resolved_at)
BEGIN
    DELETE FROM checkpoint_resolution_ordinals WHERE checkpoint_id = NEW.id;
    INSERT INTO checkpoint_resolution_ordinals(checkpoint_id) VALUES (NEW.id);
END;

CREATE INDEX IF NOT EXISTS idx_checkpoints_session_status ON checkpoints(session_id, status);
CREATE INDEX IF NOT EXISTS idx_checkpoints_session_kind ON checkpoints(session_id, kind);
CREATE INDEX IF NOT EXISTS idx_checkpoints_resolved_by_person
    ON checkpoints(resolved_by_person_id) WHERE resolved_by_person_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_checkpoints_project_pending ON checkpoints(project_id, created_at, id) WHERE status = 'pending';
-- Boot restores denied tool approvals so repeated asks keep coalescing; the
-- partial index keeps that read proportional to denials, not to history.
CREATE INDEX IF NOT EXISTS idx_checkpoints_rejected_tool_approval
    ON checkpoints(session_id, resolved_at, id)
    WHERE kind = 'tool_approval' AND status = 'rejected';

-- The same scope drives hydration and attention, including completed workers
-- and nested descendants whose human checkpoint is still pending.
CREATE VIEW IF NOT EXISTS pending_checkpoint_scopes AS
WITH RECURSIVE scopes(checkpoint_id, session_id, project_id, created_at) AS (
    SELECT c.id AS checkpoint_id, c.session_id AS session_id, c.project_id AS project_id, c.created_at AS created_at
    FROM checkpoints c
    WHERE c.status = 'pending'
    UNION
    SELECT sc.checkpoint_id AS checkpoint_id, parent.id AS session_id, parent.project_id AS project_id, sc.created_at AS created_at
    FROM scopes sc
    JOIN sessions child ON child.id = sc.session_id AND child.project_id = sc.project_id
    JOIN sessions parent ON parent.project_id = sc.project_id AND (
        parent.id = child.parent_session_id
        OR EXISTS (
            SELECT 1 FROM worker_jobs w
            WHERE w.child_session_id = child.id
              AND w.parent_session_id = parent.id
              AND w.project_id = sc.project_id
        )
    )
)
SELECT checkpoint_id, session_id, created_at FROM scopes;

-- Approval authority operation state.

CREATE TABLE IF NOT EXISTS approval_operations (
    checkpoint_id TEXT PRIMARY KEY REFERENCES checkpoints(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    option_id TEXT NOT NULL,
    option_json TEXT NOT NULL CHECK (option_json = '' OR json_valid(option_json)),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:ApprovalOperationStatus:start
        'prepared', 'committed', 'rolled_back'
        -- codegen:ApprovalOperationStatus:end
    )),
    created_at TEXT NOT NULL,
    committed_at TEXT,
    rolled_back_at TEXT,
    -- Lossless native authority; the JSON columns hold only its screened display.
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN (
        -- codegen:AuthorityFormat:start
        '', 'native_approval_authority_v1'
        -- codegen:AuthorityFormat:end
    )),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body)))
) STRICT;

-- A person's decisions about a call that the model has not been given. The
-- first goes with the call's result; a later one gets its own message.
CREATE TABLE IF NOT EXISTS checkpoint_decision_stamps (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    checkpoint_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    decision_json TEXT NOT NULL CHECK (json_valid(decision_json)),
    after_result INTEGER NOT NULL CHECK (after_result IN (0, 1)),
    created_at TEXT NOT NULL,
    PRIMARY KEY (session_id, checkpoint_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_approval_operations_status
    ON approval_operations(status, created_at);

-- Approval authority granted for a chat's lifetime. Runtime stores hold the
-- live copy; boot replays these rows into them. Deleting the chat deletes them.
CREATE TABLE IF NOT EXISTS chat_grants (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN (
            'grant',
            'ask_quiet'
        )
    ),
    created_at TEXT NOT NULL,
    expires_at TEXT,
    -- Lossless native authority; the JSON columns hold only its screened display.
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN (
        -- codegen:AuthorityFormat:start
        '', 'native_approval_authority_v1'
        -- codegen:AuthorityFormat:end
    )),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    PRIMARY KEY (chat_session_id, id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_chat_grants_id ON chat_grants(id);

-- Database phase for a filesystem rewind journal.
CREATE TABLE IF NOT EXISTS rewind_operations (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    anchor_message_id TEXT NOT NULL,
    input_digest TEXT NOT NULL,
    project_dir TEXT NOT NULL,
    status TEXT NOT NULL CHECK (
        status IN (
        -- codegen:RewindStatus:start
        'prepared', 'applying', 'files_applied', 'committed', 'rolled_back', 'diverged'
        -- codegen:RewindStatus:end
    )
    ),
    error TEXT NOT NULL DEFAULT '',
    response_json TEXT CHECK (response_json = '' OR json_valid(response_json)),
    -- Anchor message ids eligible for checkpoint-directory cleanup once this
    -- rewind commits. Persisted up front so a crash before the cleanup sweep
    -- leaves a durable worklist rather than an unreachable anchor directory.
    checkpoint_anchor_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(checkpoint_anchor_ids_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_rewind_operations_recovery
    ON rewind_operations(status, created_at);

-- Provider call receipts opened before I/O.
-- Session ids remain after chat deletion so spend totals remain stable.
CREATE TABLE IF NOT EXISTS llm_calls (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL DEFAULT '',
    parent_session_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    caller TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:LLMCallStatus:start
        'started', 'reported', 'unknown'
        -- codegen:LLMCallStatus:end
    )),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK (prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK (completion_tokens >= 0),
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_1h_tokens >= 0),
    unpriced_tokens INTEGER NOT NULL DEFAULT 0 CHECK (unpriced_tokens >= 0),
    rate_snapshot TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(rate_snapshot)),
    cache_savings_nano_usd INTEGER NOT NULL DEFAULT 0,
    unpriced_cache_tokens INTEGER NOT NULL DEFAULT 0 CHECK (unpriced_cache_tokens >= 0),
    estimated_nano_usd INTEGER CHECK (estimated_nano_usd IS NULL OR estimated_nano_usd >= 0),
    unpriced INTEGER NOT NULL DEFAULT 0 CHECK (unpriced IN (0, 1)),
    pricing_source TEXT NOT NULL DEFAULT '',
    priced_as_of TEXT,
    started_at TEXT NOT NULL,
    completed_at TEXT,
    no_charge INTEGER NOT NULL DEFAULT 0 CHECK (no_charge IN (0, 1)),
    usage_source TEXT NOT NULL DEFAULT '' CHECK (usage_source IN ('',
        -- values:internal/cost.UsageSource
        'provider', 'provider_partial', 'host'
    ))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_llm_calls_session_started
    ON llm_calls(session_id, started_at);
CREATE INDEX IF NOT EXISTS idx_llm_calls_project_started
    ON llm_calls(project_id, started_at);
CREATE INDEX IF NOT EXISTS idx_llm_calls_status_started
    ON llm_calls(status, started_at);
-- Session-scope cost queries filter on (session_id = ? OR parent_session_id = ?).
CREATE INDEX IF NOT EXISTS idx_llm_calls_parent_session
    ON llm_calls(parent_session_id);

-- Daily call aggregates preserve cost attribution.
CREATE TABLE IF NOT EXISTS llm_call_rollups (
    project_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    parent_session_id TEXT NOT NULL DEFAULT '',
    provider_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    caller TEXT NOT NULL DEFAULT '',
    day TEXT NOT NULL,
    call_count INTEGER NOT NULL DEFAULT 0 CHECK (call_count >= 0),
    prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK (prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK (completion_tokens >= 0),
    cache_read_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_read_tokens >= 0),
    cache_write_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_tokens >= 0),
    cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_1h_tokens >= 0),
    unpriced_tokens INTEGER NOT NULL DEFAULT 0 CHECK (unpriced_tokens >= 0),
    rate_snapshot TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(rate_snapshot)),
    cache_savings_nano_usd INTEGER NOT NULL DEFAULT 0,
    unpriced_cache_tokens INTEGER NOT NULL DEFAULT 0 CHECK (unpriced_cache_tokens >= 0),
    estimated_nano_usd INTEGER NOT NULL DEFAULT 0 CHECK (estimated_nano_usd >= 0),
    unpriced_count INTEGER NOT NULL DEFAULT 0 CHECK (unpriced_count >= 0),
    priced_count INTEGER NOT NULL DEFAULT 0 CHECK (priced_count >= 0),
    pricing_source TEXT NOT NULL DEFAULT '',
    priced_as_of TEXT NOT NULL DEFAULT '',
    usage_source TEXT NOT NULL DEFAULT '',
    no_charge INTEGER NOT NULL DEFAULT 0 CHECK (no_charge IN (0, 1)),
    PRIMARY KEY (project_id, session_id, parent_session_id, provider_id, model, caller, day, pricing_source, priced_as_of, usage_source, no_charge, rate_snapshot)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_llm_call_rollups_project_day
    ON llm_call_rollups(project_id, day);
CREATE INDEX IF NOT EXISTS idx_llm_call_rollups_session_day
    ON llm_call_rollups(session_id, day);
CREATE INDEX IF NOT EXISTS idx_llm_call_rollups_parent_session
    ON llm_call_rollups(parent_session_id);

-- Lifetime receipt totals bound report reads by attribution, not call history.
CREATE TABLE llm_cost_totals (
    project_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    parent_session_id TEXT NOT NULL,
    caller TEXT NOT NULL,
    status TEXT NOT NULL,
    pricing_source TEXT NOT NULL,
    priced_as_of TEXT NOT NULL,
    usage_source TEXT NOT NULL,
    no_charge INTEGER NOT NULL,
    priced INTEGER NOT NULL,
    call_count INTEGER NOT NULL,
    prompt_tokens INTEGER NOT NULL,
    completion_tokens INTEGER NOT NULL,
    cache_read_tokens INTEGER NOT NULL,
    cache_write_tokens INTEGER NOT NULL,
    unpriced_tokens INTEGER NOT NULL,
    cache_savings_nano_usd INTEGER NOT NULL,
    unpriced_cache_tokens INTEGER NOT NULL,
    estimated_nano_usd INTEGER NOT NULL,
    PRIMARY KEY (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_llm_cost_totals_session ON llm_cost_totals(session_id);
CREATE INDEX idx_llm_cost_totals_parent ON llm_cost_totals(parent_session_id);

CREATE TRIGGER llm_calls_cost_totals_insert AFTER INSERT ON llm_calls BEGIN
    INSERT INTO llm_cost_totals (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced, call_count, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens, unpriced_tokens, cache_savings_nano_usd, unpriced_cache_tokens, estimated_nano_usd)
    VALUES (NEW.project_id, NEW.session_id, NEW.parent_session_id, NEW.caller, NEW.status, NEW.pricing_source, COALESCE(NEW.priced_as_of, ''), NEW.usage_source, NEW.no_charge, (NEW.estimated_nano_usd IS NOT NULL), 1, NEW.prompt_tokens, NEW.completion_tokens, NEW.cache_read_tokens, NEW.cache_write_tokens, NEW.unpriced_tokens, NEW.cache_savings_nano_usd, NEW.unpriced_cache_tokens, COALESCE(NEW.estimated_nano_usd, 0))
    ON CONFLICT (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced) DO UPDATE SET
        call_count = llm_cost_totals.call_count + excluded.call_count,
        prompt_tokens = llm_cost_totals.prompt_tokens + excluded.prompt_tokens,
        completion_tokens = llm_cost_totals.completion_tokens + excluded.completion_tokens,
        cache_read_tokens = llm_cost_totals.cache_read_tokens + excluded.cache_read_tokens,
        cache_write_tokens = llm_cost_totals.cache_write_tokens + excluded.cache_write_tokens,
        unpriced_tokens = llm_cost_totals.unpriced_tokens + excluded.unpriced_tokens,
        cache_savings_nano_usd = llm_cost_totals.cache_savings_nano_usd + excluded.cache_savings_nano_usd,
        unpriced_cache_tokens = llm_cost_totals.unpriced_cache_tokens + excluded.unpriced_cache_tokens,
        estimated_nano_usd = llm_cost_totals.estimated_nano_usd + excluded.estimated_nano_usd;
END;

CREATE TRIGGER llm_calls_cost_totals_update AFTER UPDATE ON llm_calls BEGIN
    UPDATE llm_cost_totals SET
        call_count = call_count - 1,
        prompt_tokens = prompt_tokens - OLD.prompt_tokens,
        completion_tokens = completion_tokens - OLD.completion_tokens,
        cache_read_tokens = cache_read_tokens - OLD.cache_read_tokens,
        cache_write_tokens = cache_write_tokens - OLD.cache_write_tokens,
        unpriced_tokens = unpriced_tokens - OLD.unpriced_tokens,
        cache_savings_nano_usd = cache_savings_nano_usd - OLD.cache_savings_nano_usd,
        unpriced_cache_tokens = unpriced_cache_tokens - OLD.unpriced_cache_tokens,
        estimated_nano_usd = estimated_nano_usd - COALESCE(OLD.estimated_nano_usd, 0)
    WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = OLD.status AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.estimated_nano_usd IS NOT NULL);
    DELETE FROM llm_cost_totals WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = OLD.status AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.estimated_nano_usd IS NOT NULL) AND call_count = 0;
    INSERT INTO llm_cost_totals (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced, call_count, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens, unpriced_tokens, cache_savings_nano_usd, unpriced_cache_tokens, estimated_nano_usd)
    VALUES (NEW.project_id, NEW.session_id, NEW.parent_session_id, NEW.caller, NEW.status, NEW.pricing_source, COALESCE(NEW.priced_as_of, ''), NEW.usage_source, NEW.no_charge, (NEW.estimated_nano_usd IS NOT NULL), 1, NEW.prompt_tokens, NEW.completion_tokens, NEW.cache_read_tokens, NEW.cache_write_tokens, NEW.unpriced_tokens, NEW.cache_savings_nano_usd, NEW.unpriced_cache_tokens, COALESCE(NEW.estimated_nano_usd, 0))
    ON CONFLICT (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced) DO UPDATE SET
        call_count = llm_cost_totals.call_count + excluded.call_count,
        prompt_tokens = llm_cost_totals.prompt_tokens + excluded.prompt_tokens,
        completion_tokens = llm_cost_totals.completion_tokens + excluded.completion_tokens,
        cache_read_tokens = llm_cost_totals.cache_read_tokens + excluded.cache_read_tokens,
        cache_write_tokens = llm_cost_totals.cache_write_tokens + excluded.cache_write_tokens,
        unpriced_tokens = llm_cost_totals.unpriced_tokens + excluded.unpriced_tokens,
        cache_savings_nano_usd = llm_cost_totals.cache_savings_nano_usd + excluded.cache_savings_nano_usd,
        unpriced_cache_tokens = llm_cost_totals.unpriced_cache_tokens + excluded.unpriced_cache_tokens,
        estimated_nano_usd = llm_cost_totals.estimated_nano_usd + excluded.estimated_nano_usd;
END;

CREATE TRIGGER llm_calls_cost_totals_delete AFTER DELETE ON llm_calls BEGIN
    UPDATE llm_cost_totals SET
        call_count = call_count - 1,
        prompt_tokens = prompt_tokens - OLD.prompt_tokens,
        completion_tokens = completion_tokens - OLD.completion_tokens,
        cache_read_tokens = cache_read_tokens - OLD.cache_read_tokens,
        cache_write_tokens = cache_write_tokens - OLD.cache_write_tokens,
        unpriced_tokens = unpriced_tokens - OLD.unpriced_tokens,
        cache_savings_nano_usd = cache_savings_nano_usd - OLD.cache_savings_nano_usd,
        unpriced_cache_tokens = unpriced_cache_tokens - OLD.unpriced_cache_tokens,
        estimated_nano_usd = estimated_nano_usd - COALESCE(OLD.estimated_nano_usd, 0)
    WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = OLD.status AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.estimated_nano_usd IS NOT NULL);
    DELETE FROM llm_cost_totals WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = OLD.status AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.estimated_nano_usd IS NOT NULL) AND call_count = 0;
END;

CREATE TRIGGER llm_call_rollups_cost_totals_insert AFTER INSERT ON llm_call_rollups BEGIN
    INSERT INTO llm_cost_totals (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced, call_count, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens, unpriced_tokens, cache_savings_nano_usd, unpriced_cache_tokens, estimated_nano_usd)
    VALUES (NEW.project_id, NEW.session_id, NEW.parent_session_id, NEW.caller, 'reported', NEW.pricing_source, COALESCE(NEW.priced_as_of, ''), NEW.usage_source, NEW.no_charge, (NEW.priced_count > 0), NEW.call_count, NEW.prompt_tokens, NEW.completion_tokens, NEW.cache_read_tokens, NEW.cache_write_tokens, NEW.unpriced_tokens, NEW.cache_savings_nano_usd, NEW.unpriced_cache_tokens, COALESCE(NEW.estimated_nano_usd, 0))
    ON CONFLICT (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced) DO UPDATE SET
        call_count = llm_cost_totals.call_count + excluded.call_count,
        prompt_tokens = llm_cost_totals.prompt_tokens + excluded.prompt_tokens,
        completion_tokens = llm_cost_totals.completion_tokens + excluded.completion_tokens,
        cache_read_tokens = llm_cost_totals.cache_read_tokens + excluded.cache_read_tokens,
        cache_write_tokens = llm_cost_totals.cache_write_tokens + excluded.cache_write_tokens,
        unpriced_tokens = llm_cost_totals.unpriced_tokens + excluded.unpriced_tokens,
        cache_savings_nano_usd = llm_cost_totals.cache_savings_nano_usd + excluded.cache_savings_nano_usd,
        unpriced_cache_tokens = llm_cost_totals.unpriced_cache_tokens + excluded.unpriced_cache_tokens,
        estimated_nano_usd = llm_cost_totals.estimated_nano_usd + excluded.estimated_nano_usd;
END;

CREATE TRIGGER llm_call_rollups_cost_totals_update AFTER UPDATE ON llm_call_rollups BEGIN
    UPDATE llm_cost_totals SET
        call_count = call_count - OLD.call_count,
        prompt_tokens = prompt_tokens - OLD.prompt_tokens,
        completion_tokens = completion_tokens - OLD.completion_tokens,
        cache_read_tokens = cache_read_tokens - OLD.cache_read_tokens,
        cache_write_tokens = cache_write_tokens - OLD.cache_write_tokens,
        unpriced_tokens = unpriced_tokens - OLD.unpriced_tokens,
        cache_savings_nano_usd = cache_savings_nano_usd - OLD.cache_savings_nano_usd,
        unpriced_cache_tokens = unpriced_cache_tokens - OLD.unpriced_cache_tokens,
        estimated_nano_usd = estimated_nano_usd - COALESCE(OLD.estimated_nano_usd, 0)
    WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = 'reported' AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.priced_count > 0);
    DELETE FROM llm_cost_totals WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = 'reported' AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.priced_count > 0) AND call_count = 0;
    INSERT INTO llm_cost_totals (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced, call_count, prompt_tokens, completion_tokens, cache_read_tokens, cache_write_tokens, unpriced_tokens, cache_savings_nano_usd, unpriced_cache_tokens, estimated_nano_usd)
    VALUES (NEW.project_id, NEW.session_id, NEW.parent_session_id, NEW.caller, 'reported', NEW.pricing_source, COALESCE(NEW.priced_as_of, ''), NEW.usage_source, NEW.no_charge, (NEW.priced_count > 0), NEW.call_count, NEW.prompt_tokens, NEW.completion_tokens, NEW.cache_read_tokens, NEW.cache_write_tokens, NEW.unpriced_tokens, NEW.cache_savings_nano_usd, NEW.unpriced_cache_tokens, COALESCE(NEW.estimated_nano_usd, 0))
    ON CONFLICT (project_id, session_id, parent_session_id, caller, status, pricing_source, priced_as_of, usage_source, no_charge, priced) DO UPDATE SET
        call_count = llm_cost_totals.call_count + excluded.call_count,
        prompt_tokens = llm_cost_totals.prompt_tokens + excluded.prompt_tokens,
        completion_tokens = llm_cost_totals.completion_tokens + excluded.completion_tokens,
        cache_read_tokens = llm_cost_totals.cache_read_tokens + excluded.cache_read_tokens,
        cache_write_tokens = llm_cost_totals.cache_write_tokens + excluded.cache_write_tokens,
        unpriced_tokens = llm_cost_totals.unpriced_tokens + excluded.unpriced_tokens,
        cache_savings_nano_usd = llm_cost_totals.cache_savings_nano_usd + excluded.cache_savings_nano_usd,
        unpriced_cache_tokens = llm_cost_totals.unpriced_cache_tokens + excluded.unpriced_cache_tokens,
        estimated_nano_usd = llm_cost_totals.estimated_nano_usd + excluded.estimated_nano_usd;
END;

CREATE TRIGGER llm_call_rollups_cost_totals_delete AFTER DELETE ON llm_call_rollups BEGIN
    UPDATE llm_cost_totals SET
        call_count = call_count - OLD.call_count,
        prompt_tokens = prompt_tokens - OLD.prompt_tokens,
        completion_tokens = completion_tokens - OLD.completion_tokens,
        cache_read_tokens = cache_read_tokens - OLD.cache_read_tokens,
        cache_write_tokens = cache_write_tokens - OLD.cache_write_tokens,
        unpriced_tokens = unpriced_tokens - OLD.unpriced_tokens,
        cache_savings_nano_usd = cache_savings_nano_usd - OLD.cache_savings_nano_usd,
        unpriced_cache_tokens = unpriced_cache_tokens - OLD.unpriced_cache_tokens,
        estimated_nano_usd = estimated_nano_usd - COALESCE(OLD.estimated_nano_usd, 0)
    WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = 'reported' AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.priced_count > 0);
    DELETE FROM llm_cost_totals WHERE project_id = OLD.project_id AND session_id = OLD.session_id AND parent_session_id = OLD.parent_session_id AND caller = OLD.caller AND status = 'reported' AND pricing_source = OLD.pricing_source AND priced_as_of = COALESCE(OLD.priced_as_of, '') AND usage_source = OLD.usage_source AND no_charge = OLD.no_charge AND priced = (OLD.priced_count > 0) AND call_count = 0;
END;

-- One warning latch per session and ceiling.
CREATE TABLE IF NOT EXISTS session_spend_warnings (
    session_id TEXT PRIMARY KEY,
    ceiling_nano_usd INTEGER NOT NULL CHECK (ceiling_nano_usd > 0),
    fired_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Blueprint approvals bind reviewed bytes to their sealing session.
-- Session deletion revokes the grant explicitly.
CREATE TABLE IF NOT EXISTS blueprint_approvals (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    content_digest TEXT NOT NULL,
    workflow_run_id TEXT REFERENCES workflow_runs(id) ON DELETE SET NULL,
    workflow_revision INTEGER NOT NULL DEFAULT 0 CHECK (workflow_revision >= 0),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:BlueprintApprovalStatus:start
        'approved', 'superseded', 'revoked'
        -- codegen:BlueprintApprovalStatus:end
    )),
    approved_at TEXT NOT NULL,
    -- How the approval arrived: the plan approval route or a chat reply.
    approved_via TEXT NOT NULL CHECK (approved_via IN (
        -- codegen:ApprovalChannel:start
        'api', 'chat'
        -- codegen:ApprovalChannel:end
    )),
    approved_by_person_id TEXT NOT NULL REFERENCES people(id),
    revoked_at TEXT,
    session_id TEXT NOT NULL,
    revoked_cause TEXT NOT NULL DEFAULT '' CHECK (
        revoked_cause IN ('',
        -- codegen:BlueprintGrantCause:start
        'content_changed', 'session_deleted', 'blueprint_deleted'
        -- codegen:BlueprintGrantCause:end
    )
    ),
    PRIMARY KEY (project_id, path)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_blueprint_approvals_session
    ON blueprint_approvals(session_id);
CREATE INDEX IF NOT EXISTS idx_blueprint_approvals_approver
    ON blueprint_approvals(approved_by_person_id);

-- Sidecar boot counter (Den cache reconcile via GET /health store_revision).
CREATE TABLE IF NOT EXISTS store_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE recovery_storage (
    owner TEXT PRIMARY KEY,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:RecoveryStorageState:start
        'compact', 'complete'
        -- codegen:RecoveryStorageState:end
    ))
) STRICT, WITHOUT ROWID;

-- Durable evidence ledger: one row per successful evidence-producing tool result.
-- body lives in a content-addressed blob (content_blob_objects); empty sha256
-- means an empty body ('[]').
CREATE TABLE IF NOT EXISTS evidence_records (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    handle TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    kind TEXT NOT NULL,
    shape TEXT NOT NULL DEFAULT '',
    -- Observation fidelity: structured, scraped, or opaque.
    fidelity TEXT NOT NULL DEFAULT '',
    source_tool TEXT NOT NULL DEFAULT '',
    marks_untrusted INTEGER NOT NULL DEFAULT 0 CHECK (marks_untrusted IN (0, 1)),
    path TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL DEFAULT '',
    line_ranges TEXT NOT NULL DEFAULT '{"v":1}',
    content_blob_sha256 TEXT NOT NULL DEFAULT '' CHECK (
        content_blob_sha256 = '' OR length(content_blob_sha256) = 64
    ),
    truncated INTEGER NOT NULL DEFAULT 0,
    survey INTEGER NOT NULL DEFAULT 0,
    superseded_by TEXT,
    -- Owning workspace root ID for path (scope-relative); '' marks legacy
    -- rows whose path is a normalized token under no attached root. Declared
    -- last so the shipped-store ALTER backfill yields the same column order.
    root_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, handle)
) STRICT, WITHOUT ROWID;

-- Exact delivered-window identity makes retries idempotent without weakening
-- historical handle identity or manufacturing a model response.
CREATE UNIQUE INDEX IF NOT EXISTS idx_evidence_records_source_delivery
    ON evidence_records(session_id,
        json_extract(line_ranges,'$.source_delivery.response_id'),
        json_extract(line_ranges,'$.source_delivery.delivery_id'),
        json_extract(line_ranges,'$.source_delivery.source.SHA256'),
        json_extract(line_ranges,'$.source_delivery.source.SourceID'),
        json_extract(line_ranges,'$.source_delivery.source.Revision'),
        json_extract(line_ranges,'$.source_delivery.source_start_byte'),
        json_extract(line_ranges,'$.source_delivery.source_end_byte'))
    WHERE json_type(line_ranges,'$.source_delivery')='object';

CREATE INDEX IF NOT EXISTS idx_evidence_records_session_path ON evidence_records(session_id, path);
CREATE INDEX IF NOT EXISTS idx_evidence_records_live ON evidence_records(session_id) WHERE superseded_by IS NULL;
CREATE INDEX IF NOT EXISTS idx_evidence_records_content_blob
    ON evidence_records(project_id, content_blob_sha256) WHERE content_blob_sha256 != '';
CREATE INDEX IF NOT EXISTS idx_evidence_records_custody_seq
    ON evidence_records(session_id, CAST(json_extract(line_ranges, '$.custody_seq') AS INTEGER))
    WHERE json_extract(line_ranges, '$.custody_seq') IS NOT NULL;

CREATE TRIGGER IF NOT EXISTS evidence_records_project_session_insert
BEFORE INSERT ON evidence_records
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'evidence_records project_id differs from session');
END;

-- Project-scoped bodies for model_outputs and evidence_records. tier records
-- recompression density; byte identity and the read path remain unchanged.
CREATE TABLE IF NOT EXISTS content_blob_objects (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
    byte_size INTEGER NOT NULL CHECK (byte_size >= 0),
    stored_size INTEGER NOT NULL CHECK (stored_size >= 0),
    tier TEXT NOT NULL DEFAULT 'hot' CHECK (tier IN (
        -- codegen:StorageTier:start
        'hot', 'cold'
        -- codegen:StorageTier:end
    )),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, sha256)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_content_blob_objects_project_tier
    ON content_blob_objects(project_id, tier);

-- Candidates are checked in bounded maintenance batches by internal/contentblob.
CREATE TABLE IF NOT EXISTS content_blob_reclaim_queue (
    project_id TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    PRIMARY KEY (project_id, sha256)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS queue_deleted_model_output_content_blob
AFTER DELETE ON model_outputs
WHEN OLD.content_blob_sha256 != ''
BEGIN
    INSERT OR IGNORE INTO content_blob_reclaim_queue (project_id, sha256)
    SELECT OLD.project_id, OLD.content_blob_sha256
    WHERE NOT EXISTS (
        SELECT 1 FROM model_outputs
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    ) AND NOT EXISTS (
        SELECT 1 FROM evidence_records
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    );
END;

CREATE TRIGGER IF NOT EXISTS queue_deleted_evidence_record_content_blob
AFTER DELETE ON evidence_records
WHEN OLD.content_blob_sha256 != ''
BEGIN
    INSERT OR IGNORE INTO content_blob_reclaim_queue (project_id, sha256)
    SELECT OLD.project_id, OLD.content_blob_sha256
    WHERE NOT EXISTS (
        SELECT 1 FROM model_outputs
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    ) AND NOT EXISTS (
        SELECT 1 FROM evidence_records
        WHERE project_id = OLD.project_id AND content_blob_sha256 = OLD.content_blob_sha256
    );
END;

-- Worker findings keyed by root session.
CREATE TABLE IF NOT EXISTS findings (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    agent TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL,
    ref TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_findings_session ON findings(session_id, id);

-- The latest successful model response retains each worker's bounded peer context.
CREATE TABLE worker_finding_delivery (
    worker_job_id TEXT PRIMARY KEY REFERENCES worker_jobs(id) ON DELETE CASCADE,
    response_id TEXT NOT NULL,
    cursor INTEGER NOT NULL CHECK (cursor >= 0),
    notes_json TEXT NOT NULL CHECK(json_valid(notes_json))
) STRICT;

-- Coordinator progress keyed by root session.
CREATE TABLE IF NOT EXISTS session_progress (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    workflow_run_id TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    document_version INTEGER NOT NULL DEFAULT 1 CHECK (document_version >= 1),
    -- Numbers given out are never given again, whatever becomes of their rows.
    next_item_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_item_seq >= 1),
    next_check_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_check_seq >= 1)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS session_progress_items (
    session_id TEXT NOT NULL REFERENCES session_progress(session_id) ON DELETE CASCADE,
    item_id TEXT NOT NULL CHECK (
        length(item_id) >= 2
        AND substr(item_id, 1, 1) = 'p'
        AND substr(item_id, 2, 1) GLOB '[1-9]'
        AND (length(item_id) = 2 OR substr(item_id, 3) NOT GLOB '*[^0-9]*')
    ),
    ord INTEGER NOT NULL CHECK (ord >= 0),
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:ProgressItemState:start
        'pending', 'done', 'na', 'optional'
        -- codegen:ProgressItemState:end
    )),
    label TEXT NOT NULL CHECK (length(trim(label)) > 0 AND length(label) <= 8000),
    PRIMARY KEY (session_id, item_id),
    UNIQUE (session_id, ord)
) STRICT, WITHOUT ROWID;

-- Project-attributed search projection (retention-exempt).
CREATE TABLE IF NOT EXISTS evidence_index (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    source TEXT NOT NULL,
    hit_kind TEXT NOT NULL CHECK (length(trim(hit_kind)) > 0),
    session_id TEXT,
    -- Captured at index time because projections outlive worker sessions.
    root_session_id TEXT,
    message_id TEXT,
    source_ref TEXT,
    leg_id TEXT,
    -- handle is the evidence-ledger handle (read#3, command#2) that addresses
    -- the recorded body; tool is the producing tool's name.
    handle TEXT,
    tool TEXT,
    kind TEXT,
    shape TEXT,
    role TEXT,
    path TEXT,
    line INTEGER,
    url TEXT,
    snippet TEXT,
    verified INTEGER,
    hint_code TEXT,
    check_id TEXT,
    trust TEXT,
    truncated INTEGER,
    ts TEXT,
    workflow_run_id TEXT,
    verdict TEXT,
    untrusted INTEGER,
    -- Tombstones retain projection identity without content.
    tombstoned INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX IF NOT EXISTS idx_evidence_index_project_kind_ts ON evidence_index(project_id, kind, ts);
CREATE INDEX IF NOT EXISTS idx_evidence_index_source_ts ON evidence_index(source, ts);
CREATE INDEX IF NOT EXISTS idx_evidence_index_session_id ON evidence_index(session_id);
CREATE INDEX IF NOT EXISTS idx_evidence_index_root_session_id ON evidence_index(root_session_id);
CREATE INDEX IF NOT EXISTS idx_evidence_index_handle ON evidence_index(handle);
CREATE INDEX IF NOT EXISTS idx_evidence_index_path ON evidence_index(path);
CREATE INDEX IF NOT EXISTS idx_evidence_index_shape ON evidence_index(shape);
CREATE INDEX IF NOT EXISTS idx_evidence_index_leg_id ON evidence_index(leg_id);
CREATE INDEX IF NOT EXISTS idx_evidence_index_verified ON evidence_index(verified);
CREATE INDEX IF NOT EXISTS idx_evidence_index_hint_code ON evidence_index(hint_code);
CREATE INDEX IF NOT EXISTS idx_evidence_index_trust ON evidence_index(trust);
CREATE INDEX IF NOT EXISTS idx_evidence_index_workflow_run_id ON evidence_index(workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_evidence_index_verdict ON evidence_index(verdict);
CREATE INDEX IF NOT EXISTS idx_evidence_index_untrusted ON evidence_index(untrusted);
CREATE INDEX IF NOT EXISTS idx_evidence_index_tombstoned ON evidence_index(tombstoned);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
    content,
    kind,
    content='messages',
    content_rowid='rowid'
);

CREATE VIRTUAL TABLE IF NOT EXISTS evidence_fts USING fts5(
    snippet,
    path,
    url,
    content='evidence_index',
    content_rowid='rowid'
);

CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.search_visible;
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.search_visible;
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.search_visible;
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.search_visible;
END;

CREATE TRIGGER IF NOT EXISTS evidence_fts_insert AFTER INSERT ON evidence_index BEGIN
    INSERT INTO evidence_fts(rowid, snippet, path, url)
    VALUES (new.rowid, new.snippet, new.path, new.url);
END;

CREATE TRIGGER IF NOT EXISTS evidence_fts_delete AFTER DELETE ON evidence_index BEGIN
    INSERT INTO evidence_fts(evidence_fts, rowid, snippet, path, url)
    VALUES ('delete', old.rowid, old.snippet, old.path, old.url);
END;

CREATE TRIGGER IF NOT EXISTS evidence_fts_update AFTER UPDATE ON evidence_index BEGIN
    INSERT INTO evidence_fts(evidence_fts, rowid, snippet, path, url)
    VALUES ('delete', old.rowid, old.snippet, old.path, old.url);
    INSERT INTO evidence_fts(rowid, snippet, path, url)
    VALUES (new.rowid, new.snippet, new.path, new.url);
END;

-- Latches periodic FTS5 'optimize' merges (retention.go) so they run on an
-- interval, not on every maintenance signal.
CREATE TABLE IF NOT EXISTS fts_maintenance (
    name TEXT PRIMARY KEY,
    last_optimized_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Per-session prompt compaction projection.
CREATE TABLE IF NOT EXISTS compaction_views (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL,
    view_json TEXT NOT NULL CHECK (view_json = '' OR json_valid(view_json)),
    covered_through_ord INTEGER NOT NULL CHECK (covered_through_ord >= 0),
    covered_through_message_id TEXT REFERENCES messages(id) ON DELETE CASCADE,
    source_seq INTEGER NOT NULL CHECK (source_seq >= 0),
    tokens_before INTEGER NOT NULL DEFAULT 0,
    tokens_after INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    CHECK (
        (covered_through_ord = 0 AND covered_through_message_id IS NULL) OR
        (covered_through_ord > 0 AND covered_through_message_id IS NOT NULL)
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_compaction_views_covered_message
    ON compaction_views(covered_through_message_id);

-- Bounded durable staged enrichment candidate per session, owning its spills until promotion or discard.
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

-- Bounded memo for the last unproductive session summary; no canonical content.
CREATE TABLE IF NOT EXISTS compaction_attempts (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    revision TEXT NOT NULL,
    reason TEXT NOT NULL CHECK (reason = 'insufficient_savings')
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS chunk_projections (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    projection_json TEXT NOT NULL CHECK (json_valid(projection_json)),
	PRIMARY KEY (session_id, message_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_chunk_projections_message
    ON chunk_projections(message_id);

-- Per-session authorization-context hash chain.
CREATE TABLE IF NOT EXISTS authorization_contexts (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    context_seq INTEGER NOT NULL,
    prev_hash TEXT NOT NULL DEFAULT '',
    row_hash TEXT NOT NULL,
    hash_version INTEGER NOT NULL DEFAULT 1,
    ts TEXT NOT NULL,
    worker_job_id TEXT NOT NULL DEFAULT '',
    parent_session_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    agent_type TEXT NOT NULL DEFAULT '',
    tool_profile TEXT NOT NULL DEFAULT '',
    posture TEXT NOT NULL DEFAULT '',
    approval_posture TEXT NOT NULL DEFAULT '',
    allowed_tools_json TEXT NOT NULL DEFAULT '[]' CHECK (allowed_tools_json = '' OR json_valid(allowed_tools_json)),
    deny_tools_json TEXT NOT NULL DEFAULT '[]' CHECK (deny_tools_json = '' OR json_valid(deny_tools_json)),
    mcp_deny_json TEXT NOT NULL DEFAULT '[]' CHECK (mcp_deny_json = '' OR json_valid(mcp_deny_json)),
    read_globs_json TEXT NOT NULL DEFAULT '[]' CHECK (read_globs_json = '' OR json_valid(read_globs_json)),
    write_globs_json TEXT NOT NULL DEFAULT '[]' CHECK (write_globs_json = '' OR json_valid(write_globs_json)),
    ask_rules_json TEXT NOT NULL DEFAULT '[]' CHECK (ask_rules_json = '' OR json_valid(ask_rules_json)),
    grants_json TEXT NOT NULL DEFAULT '[]' CHECK (grants_json = '' OR json_valid(grants_json)),
    chat_grants_json TEXT NOT NULL DEFAULT '[]' CHECK (chat_grants_json = '' OR json_valid(chat_grants_json)),
    never_ask INTEGER NOT NULL DEFAULT 0,
    max_tool_loops INTEGER NOT NULL DEFAULT 0,
    mcp_inventory_json TEXT NOT NULL DEFAULT '{}' CHECK (mcp_inventory_json = '' OR json_valid(mcp_inventory_json)),
    spawn_allowlist_json TEXT NOT NULL DEFAULT '[]' CHECK (spawn_allowlist_json = '' OR json_valid(spawn_allowlist_json)),
    worker_tool_budget_json TEXT NOT NULL DEFAULT '{}' CHECK (worker_tool_budget_json = '' OR json_valid(worker_tool_budget_json)),
    config_hash TEXT NOT NULL DEFAULT '',
    UNIQUE (session_id, context_seq)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_authorization_contexts_project ON authorization_contexts(project_id, ts);
CREATE INDEX IF NOT EXISTS idx_authorization_contexts_agent ON authorization_contexts(agent_type, ts);

CREATE TRIGGER IF NOT EXISTS authorization_contexts_immutable
BEFORE UPDATE ON authorization_contexts
BEGIN
    SELECT RAISE(ABORT, 'authorization_contexts rows are immutable');
END;

-- Per-session authorization-decision hash chain.
CREATE TABLE IF NOT EXISTS authz_events (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    event_seq INTEGER NOT NULL,
    prev_hash TEXT NOT NULL DEFAULT '',
    row_hash TEXT NOT NULL,
    hash_version INTEGER NOT NULL DEFAULT 1,
    ts TEXT NOT NULL,
    context_seq INTEGER NOT NULL DEFAULT 0,
    action TEXT NOT NULL,
    outcome TEXT NOT NULL,
    resolved_by TEXT NOT NULL,
    -- The person whose action settled the event now: an answer, a stop, a
    -- revocation. Standing decisions, policy, and expiry name none.
    resolver_person_id TEXT REFERENCES people(id)
        CHECK (resolver_person_id IS NULL OR resolved_by IN (
            -- codegen:ResolvedBy.person:start
            'human', 'user_stop'
            -- codegen:ResolvedBy.person:end
        )),
    tool_name TEXT NOT NULL DEFAULT '',
    reject_code TEXT NOT NULL DEFAULT '',
    detail_json TEXT NOT NULL DEFAULT '{}' CHECK (detail_json = '' OR json_valid(detail_json)),
    config_hash TEXT NOT NULL DEFAULT '',
    UNIQUE (session_id, event_seq)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_authz_events_session_ts ON authz_events(session_id, ts);
CREATE INDEX IF NOT EXISTS idx_authz_events_resolver_person
    ON authz_events(resolver_person_id) WHERE resolver_person_id IS NOT NULL;

CREATE TRIGGER IF NOT EXISTS authz_events_immutable
BEFORE UPDATE ON authz_events
BEGIN
    SELECT RAISE(ABORT, 'authz_events rows are immutable');
END;

-- API operations a person invoked, as the operation catalog declares them.
-- Rows outlive the sessions and projects they name, so those ids are not
-- foreign keys.
CREATE TABLE IF NOT EXISTS person_actions (
    id TEXT PRIMARY KEY CHECK (length(id) = 36),
    person_id TEXT NOT NULL REFERENCES people(id),
    operation_id TEXT NOT NULL CHECK (length(trim(operation_id)) > 0),
    path_params_json TEXT NOT NULL CHECK (json_valid(path_params_json) AND json_type(path_params_json) = 'object'),
    subject_json TEXT NOT NULL CHECK (json_valid(subject_json) AND json_type(subject_json) = 'object'),
    status INTEGER NOT NULL CHECK (status BETWEEN 100 AND 599),
    recorded_at TEXT NOT NULL CHECK (recorded_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z')
) STRICT;

CREATE INDEX IF NOT EXISTS idx_person_actions_recorded
    ON person_actions(recorded_at, id);
CREATE INDEX IF NOT EXISTS idx_person_actions_person
    ON person_actions(person_id, recorded_at, id);

CREATE TRIGGER IF NOT EXISTS person_actions_immutable
BEFORE UPDATE ON person_actions
BEGIN
    SELECT RAISE(ABORT, 'person_actions rows are immutable');
END;

-- Sparse logical file identities.
CREATE TABLE IF NOT EXISTS source_files (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    entry_kind TEXT NOT NULL CHECK (entry_kind IN (
        -- codegen:SourceEntryKind:start
        'file', 'directory', 'link'
        -- codegen:SourceEntryKind:end
    )),
    created_ts TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_source_files_project ON source_files(project_id, created_ts, id);

-- Outside files a chat touched. A reference keeps the file's history; deleting
-- the chat releases it.
CREATE TABLE IF NOT EXISTS source_chat_files (
    session_id TEXT NOT NULL,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    changed INTEGER NOT NULL DEFAULT 0 CHECK (changed IN (0, 1)),
    read INTEGER NOT NULL DEFAULT 0 CHECK (read IN (0, 1)),
    opened INTEGER NOT NULL DEFAULT 0 CHECK (opened IN (0, 1)),
    first_ts TEXT NOT NULL,
    last_ts TEXT NOT NULL,
    CHECK (changed + read + opened > 0),
    PRIMARY KEY (session_id, file_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_chat_files_file ON source_chat_files(file_id);

-- Deleted sessions whose detached source_chat_files and unreferenced outside
-- files still await bounded physical reclamation.
CREATE TABLE IF NOT EXISTS session_delete_reclamations (
    session_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE
) STRICT;
CREATE INDEX IF NOT EXISTS idx_session_delete_reclamations_project ON session_delete_reclamations(project_id);

-- A reference names a root chat and a file of the chat's project.
CREATE TRIGGER IF NOT EXISTS source_chat_files_chat_insert
BEFORE INSERT ON source_chat_files
WHEN NOT EXISTS (
    SELECT 1 FROM sessions s JOIN source_files f ON f.project_id = s.project_id
    WHERE s.id = new.session_id AND f.id = new.file_id AND s.parent_session_id IS NULL
)
BEGIN
    SELECT RAISE(ABORT, 'source_chat_files session_id is not a root chat of the file project');
END;

-- Where a root chat has worked outside the project: an outside-namespace
-- folder, repository work tree, or exact file. Hiding presents nothing and
-- revokes nothing.
CREATE TABLE IF NOT EXISTS source_chat_locations (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    anchor TEXT NOT NULL CHECK (anchor != '' AND substr(anchor, 1, 1) != '/'),
    anchor_identity TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/sourceledger.ChatLocationKind
        'repository', 'folder', 'file'
    )),
    hidden INTEGER NOT NULL DEFAULT 0 CHECK (hidden IN (0, 1)),
    created_ts TEXT NOT NULL,
    UNIQUE(session_id, anchor)
) STRICT;

CREATE TRIGGER IF NOT EXISTS source_chat_locations_chat_insert
BEFORE INSERT ON source_chat_locations
WHEN NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = new.session_id AND s.parent_session_id IS NULL)
BEGIN
    SELECT RAISE(ABORT, 'source_chat_locations session_id is not a root chat');
END;

-- Last observed git position per attached root. A row states what was true at
-- observed_ts; transitions are minted by comparing a fresh reading against it.
-- A detached root has no position to state, so the row leaves with it.
-- Recorded transitions stay: operations reference them.
CREATE TABLE IF NOT EXISTS source_git_heads (
    branch_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL REFERENCES project_roots(id) ON DELETE CASCADE,
    repo_state TEXT NOT NULL CHECK (repo_state IN (
        -- values:internal/gitstate.RepoState
        'repo', 'no_repo', 'unreadable'
    )),
    head_commit TEXT NOT NULL DEFAULT '',
    head_ref TEXT NOT NULL DEFAULT '',
    observed_ts TEXT NOT NULL,
    PRIMARY KEY (project_id, branch_id, root_id)
) STRICT, WITHOUT ROWID;

-- Observed git ref movements, one row per reflog entry (or lifecycle change),
-- on the same project source-history clock as versions and effects so git
-- activity interleaves with file history in time. Kinds are the
-- SourceGitChangeKind wire vocabulary (docs/openapi/vocab/SourceGitChangeKind.yaml).
CREATE TABLE IF NOT EXISTS source_git_transitions (
    id TEXT PRIMARY KEY,
    branch_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN (
        -- codegen:SourceGitChangeKind:start
        'checkout', 'commit', 'amend', 'merge', 'rebase', 'pull', 'reset', 'cherry_pick', 'revert', 'clone', 'repo_appeared', 'repo_gone', 'other', 'unknown'
        -- codegen:SourceGitChangeKind:end
    )),
    from_commit TEXT NOT NULL DEFAULT '',
    to_commit TEXT NOT NULL DEFAULT '',
    from_ref TEXT NOT NULL DEFAULT '',
    to_ref TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0 CHECK (turn >= 0),
    tool_call_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    command_window_id TEXT REFERENCES source_command_windows(id),
    ordinal INTEGER NOT NULL CHECK (ordinal > 0),
    observed_ts TEXT NOT NULL
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_git_transitions_project_ordinal
    ON source_git_transitions(project_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_source_git_transitions_root
    ON source_git_transitions(project_id, root_id, ordinal DESC);

CREATE INDEX idx_source_git_transitions_session
    ON source_git_transitions(project_id, session_id, turn, ordinal DESC) WHERE session_id != '';
CREATE INDEX idx_source_git_transitions_command_window
    ON source_git_transitions(command_window_id) WHERE command_window_id IS NOT NULL;

-- One host-run command's observation window on the project's source clock.
-- Reconcile passes attribute drift observed while it is open to it and admit
-- untracked files its start snapshot did not hold. A window that observed
-- nothing and compared every folder it covered is removed when it ends. State
-- is the SourceCommandWindowState wire vocabulary (docs/openapi/vocab).
-- Only the project's own tree has observation windows: a worker's branch
-- commands mutate an overlay whose promotion records the change.
CREATE TABLE IF NOT EXISTS source_command_windows (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL,
    turn INTEGER NOT NULL DEFAULT 0,
    tool_call_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL,
    command_line TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:SourceCommandWindowState:start
        'running', 'ended', 'interrupted'
        -- codegen:SourceCommandWindowState:end
    )),
    admission_mode TEXT NOT NULL DEFAULT '',
    ordinal INTEGER NOT NULL CHECK (ordinal > 0),
    started_ts TEXT NOT NULL,
    ended_ts TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_command_windows_project_ordinal
    ON source_command_windows(project_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_source_command_windows_session
    ON source_command_windows(project_id, session_id, turn);

-- How much of each folder a command observation window compared: complete,
-- partial with the folders it did not enter, or not observed with one reason.
-- path is the folder within root_id: empty for an attached root's whole tree,
-- the outside-namespace path of an outside write root, and empty under the
-- outside namespace for every host folder beyond the project.
CREATE TABLE IF NOT EXISTS source_command_window_coverage (
    window_id TEXT NOT NULL REFERENCES source_command_windows(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    path TEXT NOT NULL,
    coverage TEXT NOT NULL CHECK (coverage IN (
        -- codegen:SourceWindowCoverage:start
        'complete', 'partial', 'not_observed'
        -- codegen:SourceWindowCoverage:end
    )),
    reason TEXT NOT NULL DEFAULT '' CHECK (reason IN ('',
        -- codegen:SourceWindowGapReason:start
        'unconfined', 'baseline_incomplete', 'canceled', 'io_error', 'settlement_failed', 'time_budget', 'shared_temp'
        -- codegen:SourceWindowGapReason:end
    )),
    boundaries_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(boundaries_json)),
    omitted_boundaries INTEGER NOT NULL DEFAULT 0 CHECK (omitted_boundaries >= 0),
    CHECK ((coverage = 'not_observed') = (reason != '')),
    CHECK (coverage = 'partial' OR (boundaries_json = '[]' AND omitted_boundaries = 0)),
    PRIMARY KEY (window_id, root_id, path)
) STRICT, WITHOUT ROWID;

-- Causal actions with ordered effects. branch_id is where the action landed;
-- job_id is who authored it. An overlay promotion lands on the trunk while
-- job_id still names the worker, so the two differ.
CREATE TABLE IF NOT EXISTS source_operations (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch_id TEXT NOT NULL DEFAULT '',
    origin TEXT NOT NULL CHECK (origin IN (
        -- codegen:SourceChangeOrigin:start
        'agent', 'user', 'external'
        -- codegen:SourceChangeOrigin:end
    )),
    -- The person behind an in-app user operation; agents and outside changes name none.
    person_id TEXT REFERENCES people(id) CHECK ((origin = 'user') = (person_id IS NOT NULL)),
    cause TEXT NOT NULL,
    actor_label TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    job_id TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0,
    tool_call_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    batch_id TEXT NOT NULL DEFAULT '',
    operation_key TEXT NOT NULL DEFAULT '',
    capture_quality TEXT NOT NULL CHECK (capture_quality IN (
        -- codegen:CaptureQuality:start
        'exact', 'observed', 'reconciled'
        -- codegen:CaptureQuality:end
    )),
    started_ts TEXT NOT NULL,
    committed_ts TEXT NOT NULL,
    -- The git ref movement this operation's effects trace to, set only by the
    -- reconcile pass that observed the movement.
    git_transition_id TEXT REFERENCES source_git_transitions(id),
    -- The command observation window open when a reconcile pass observed
    -- this operation's effects; null for operations no window covered.
    command_window_id TEXT REFERENCES source_command_windows(id)
) STRICT;
CREATE INDEX IF NOT EXISTS idx_source_operations_project ON source_operations(project_id, committed_ts, id);
CREATE INDEX IF NOT EXISTS idx_source_operations_session ON source_operations(project_id, session_id, turn, committed_ts) WHERE session_id != '';
CREATE INDEX IF NOT EXISTS idx_source_operations_job ON source_operations(project_id, job_id, committed_ts) WHERE job_id != '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_operations_key ON source_operations(project_id, operation_key) WHERE operation_key != '';
CREATE INDEX IF NOT EXISTS idx_source_operations_git_transition_fk ON source_operations(git_transition_id);
CREATE INDEX IF NOT EXISTS idx_source_operations_person ON source_operations(person_id) WHERE person_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_source_operations_command_window_fk ON source_operations(command_window_id);

-- Immutable file states, including location. A state's landing says whether
-- its bytes ever reached the working file.
CREATE TABLE IF NOT EXISTS source_versions (
    id TEXT PRIMARY KEY,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch_id TEXT NOT NULL DEFAULT '',
    parent_version_id TEXT REFERENCES source_versions(id),
    derived_from_version_id TEXT REFERENCES source_versions(id),
    operation_id TEXT REFERENCES source_operations(id),
    root_id TEXT NOT NULL,
    path TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:SourceVersionState:start
        'content', 'directory', 'link', 'absent', 'unresolved'
        -- codegen:SourceVersionState:end
    )),
    content_sha256 TEXT NOT NULL DEFAULT '',
    byte_size INTEGER NOT NULL DEFAULT 0 CHECK (byte_size >= 0),
    capture_state TEXT NOT NULL CHECK (capture_state IN (
        -- codegen:CaptureState:start
        'stored', 'metadata_only', 'not_applicable'
        -- codegen:CaptureState:end
    )),
    capture_reason TEXT NOT NULL DEFAULT '',
    capture_quality TEXT NOT NULL CHECK (capture_quality IN (
        -- codegen:CaptureQuality:start
        'exact', 'observed', 'reconciled'
        -- codegen:CaptureQuality:end
    )),
    created_ts TEXT NOT NULL,
    -- Position in the project's source-history clock, shared with source_effects.
    -- Every retained state is addressable, including states no effect produced.
    seq INTEGER NOT NULL CHECK (seq > 0),
    -- Where these bytes landed: 'working_file' is a state the file itself
    -- held, 'editor_document' an agent edit that reached only the open document.
    landing TEXT NOT NULL DEFAULT 'working_file'
        CHECK (landing IN (
            -- codegen:SourceVersionLanding:start
            'working_file', 'editor_document'
            -- codegen:SourceVersionLanding:end
        )),
    CHECK (
        (state IN (
            -- codegen:SourceVersionState.content_bearing:start
            'content', 'link'
            -- codegen:SourceVersionState.content_bearing:end
        ) AND content_sha256 != '' AND capture_state != 'not_applicable') OR
        (state IN (
            -- codegen:SourceVersionState.contentless:start
            'directory', 'absent'
            -- codegen:SourceVersionState.contentless:end
        ) AND content_sha256 = '' AND capture_state = 'not_applicable') OR
        (state = 'unresolved' AND content_sha256 = '' AND capture_state = 'metadata_only' AND capture_reason != '')
    )
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_versions_project_seq ON source_versions(project_id, seq);
CREATE INDEX IF NOT EXISTS idx_source_versions_file ON source_versions(file_id, seq DESC);
CREATE INDEX IF NOT EXISTS idx_source_versions_working_path
    ON source_versions(project_id, branch_id, root_id, path, seq DESC) WHERE landing = 'working_file';
CREATE INDEX IF NOT EXISTS idx_source_versions_operation ON source_versions(operation_id) WHERE operation_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_source_versions_content ON source_versions(content_sha256) WHERE content_sha256 != '';

-- Directory identity is independent of its current parent and name.
CREATE TABLE IF NOT EXISTS source_directories (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch_id TEXT NOT NULL DEFAULT '',
    root_id TEXT NOT NULL,
    parent_id TEXT REFERENCES source_directories(id),
    name TEXT NOT NULL,
    present INTEGER NOT NULL CHECK (present IN (0, 1)),
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    observed_ts TEXT NOT NULL,
    recovery_key TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_directories_root ON source_directories(project_id, branch_id, root_id) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_directories_name ON source_directories(parent_id, name) WHERE present = 1;
CREATE INDEX IF NOT EXISTS idx_source_directories_recovery ON source_directories(project_id, branch_id, root_id, recovery_key) WHERE recovery_key != '';
CREATE INDEX IF NOT EXISTS idx_source_directories_parent ON source_directories(parent_id, name);

CREATE TABLE IF NOT EXISTS source_head_entries (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch_id TEXT NOT NULL DEFAULT '',
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    version_id TEXT NOT NULL REFERENCES source_versions(id),
    root_id TEXT NOT NULL,
    directory_id TEXT NOT NULL REFERENCES source_directories(id),
    name TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:SourceVersionState:start
        'content', 'directory', 'link', 'absent', 'unresolved'
        -- codegen:SourceVersionState:end
    )),
    content_sha256 TEXT NOT NULL DEFAULT '',
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    observed_ts TEXT NOT NULL,
    PRIMARY KEY (project_id, branch_id, file_id)
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_head_entries_live_name ON source_head_entries(directory_id, name) WHERE state != 'absent';
CREATE INDEX IF NOT EXISTS idx_source_head_entries_changed ON source_head_entries(project_id, ordinal DESC, file_id);
CREATE INDEX IF NOT EXISTS idx_source_head_entries_content ON source_head_entries(content_sha256) WHERE state = 'content';
CREATE INDEX IF NOT EXISTS idx_source_head_entries_version ON source_head_entries(version_id);
CREATE INDEX IF NOT EXISTS idx_source_head_entries_file ON source_head_entries(file_id);

-- Point reads walk only the selected entry's ancestry. Enumerations choose their own scope.
CREATE VIEW IF NOT EXISTS source_branch_heads AS
SELECT h.project_id, h.branch_id, h.file_id, h.version_id, h.root_id,
    COALESCE((WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT path FROM lineage WHERE parent_id IS NULL), '') AS path,
    CASE WHEN (WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT present FROM lineage WHERE parent_id IS NULL) = 0 THEN 'absent' ELSE h.state END AS state,
    CASE WHEN (WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT present FROM lineage WHERE parent_id IS NULL) = 0 THEN '' ELSE h.content_sha256 END AS content_sha256,
    max(h.ordinal, COALESCE((WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT ordinal FROM lineage WHERE parent_id IS NULL), 0)) AS ordinal,
    CASE WHEN (WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT ordinal FROM lineage WHERE parent_id IS NULL) > h.ordinal THEN (WITH RECURSIVE lineage(id, parent_id, path, present, ordinal, observed_ts) AS (
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN h.name ELSE d.name || '/' || h.name END,
            d.present, d.ordinal, d.observed_ts
        FROM source_directories d WHERE d.id = h.directory_id
        UNION ALL
        SELECT d.id, d.parent_id,
            CASE WHEN d.name = '' THEN l.path ELSE d.name || '/' || l.path END,
            min(d.present, l.present), max(d.ordinal, l.ordinal),
            CASE WHEN d.ordinal > l.ordinal THEN d.observed_ts ELSE l.observed_ts END
        FROM source_directories d JOIN lineage l ON d.id = l.parent_id
    ) SELECT observed_ts FROM lineage WHERE parent_id IS NULL) ELSE h.observed_ts END AS observed_ts
FROM source_head_entries h;

-- Ordered effects with exact version endpoints.
CREATE TABLE IF NOT EXISTS source_effects (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL REFERENCES source_operations(id),
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    before_version_id TEXT REFERENCES source_versions(id),
    after_version_id TEXT NOT NULL REFERENCES source_versions(id),
    root_id TEXT NOT NULL,
    path TEXT NOT NULL,
    from_root_id TEXT NOT NULL DEFAULT '',
    from_path TEXT NOT NULL DEFAULT '',
    op TEXT NOT NULL CHECK (op IN (
        -- values:pkg/api.SourceChangeOp
        'create', 'write', 'rename', 'delete'
    )),
    entry_kind TEXT NOT NULL CHECK (entry_kind IN (
        -- codegen:SourceEntryKind:start
        'file', 'directory', 'link'
        -- codegen:SourceEntryKind:end
    )),
    ordinal INTEGER NOT NULL,
    walk_visible INTEGER NOT NULL DEFAULT 1 CHECK (walk_visible IN (0, 1)),
    created_ts TEXT NOT NULL,
    epoch TEXT NOT NULL DEFAULT '',
    change_class TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_effects_project_ordinal ON source_effects(project_id, epoch, ordinal);
CREATE INDEX IF NOT EXISTS idx_source_effects_file ON source_effects(file_id, ordinal DESC);
CREATE INDEX IF NOT EXISTS idx_source_effects_operation ON source_effects(operation_id, ordinal);
CREATE INDEX IF NOT EXISTS idx_source_effects_session_lens ON source_effects(project_id, ordinal DESC, file_id);

-- Immutable workspace boundaries in the source-history clock.
CREATE TABLE IF NOT EXISTS source_checkpoints (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- codegen:SourceCheckpointKind:start
        'tracking', 'session', 'turn', 'named'
        -- codegen:SourceCheckpointKind:end
    )),
    label TEXT NOT NULL DEFAULT '',
    parent_id TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    turn INTEGER NOT NULL DEFAULT 0,
    created_ordinal INTEGER NOT NULL DEFAULT 0,
    created_ts TEXT NOT NULL,
    CHECK (
        (kind = 'tracking' AND session_id = '' AND turn = 0) OR
        (kind = 'session' AND session_id != '' AND turn = 0) OR
        (kind = 'turn' AND session_id != '' AND turn > 0) OR
        (kind = 'named' AND session_id = '' AND turn = 0)
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_source_checkpoints_project_kind_ts
    ON source_checkpoints(project_id, kind, created_ts, id);
CREATE INDEX IF NOT EXISTS idx_source_checkpoints_session ON source_checkpoints(session_id, turn) WHERE session_id != '';

-- The git position each root held when a checkpoint was taken, copied from
-- source_git_heads at creation.
CREATE TABLE IF NOT EXISTS source_checkpoint_git_states (
    checkpoint_id TEXT NOT NULL REFERENCES source_checkpoints(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    repo_state TEXT NOT NULL CHECK (repo_state IN (
        -- values:internal/gitstate.RepoState
        'repo', 'no_repo', 'unreadable'
    )),
    head_commit TEXT NOT NULL DEFAULT '',
    head_ref TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (checkpoint_id, root_id)
) STRICT, WITHOUT ROWID;

-- What the reader has seen of each logical file. The latest look covered the
-- effects in (seen_after_ordinal, through_ordinal]; seen_ts orders the Seen list.
CREATE TABLE IF NOT EXISTS source_presentation_watermarks (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    seen_after_ordinal INTEGER NOT NULL CHECK (seen_after_ordinal >= 0),
    through_ordinal INTEGER NOT NULL CHECK (through_ordinal >= seen_after_ordinal),
    displayed_effect_id TEXT NOT NULL REFERENCES source_effects(id),
    seen_ts TEXT NOT NULL,
    PRIMARY KEY (project_id, file_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_presentation_watermarks_seen ON source_presentation_watermarks(project_id, seen_ts DESC, file_id);

-- Pending primary-workspace agent effects; watermarks record completion.
CREATE TABLE IF NOT EXISTS source_agent_presentations (
    effect_id TEXT PRIMARY KEY REFERENCES source_effects(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_source_agent_presentations_file ON source_agent_presentations(project_id, file_id, ordinal);

-- Metadata for revision content stored beside store.db. The git object ids are
-- pure functions of the plaintext bytes (sha over "blob <len>\0" + content in
-- both git hash formats), derived at capture so any stored state joins against
-- git tree listings without reading the repository.
CREATE TABLE IF NOT EXISTS source_blob_objects (
    sha256 TEXT PRIMARY KEY,
    size INTEGER NOT NULL CHECK (size >= 0),
    stored_size INTEGER NOT NULL CHECK (stored_size >= 0),
    storage_relpath TEXT NOT NULL UNIQUE,
    git_oid_sha1 TEXT NOT NULL,
    git_oid_sha256 TEXT NOT NULL
) STRICT;

-- Candidates are checked in bounded maintenance batches.
CREATE TABLE IF NOT EXISTS source_blob_reclaim_queue (
    sha256 TEXT PRIMARY KEY REFERENCES source_blob_objects(sha256) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS queue_new_source_blob
AFTER INSERT ON source_blob_objects
BEGIN
    INSERT OR IGNORE INTO source_blob_reclaim_queue (sha256) VALUES (NEW.sha256);
END;

-- Per-line attribution intervals follow file identity across moves.
CREATE TABLE IF NOT EXISTS source_line_attr (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    branch_id TEXT NOT NULL DEFAULT '',
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    start_line INTEGER NOT NULL,
    end_line INTEGER NOT NULL,
    effect_id TEXT NOT NULL REFERENCES source_effects(id) ON DELETE CASCADE,
    PRIMARY KEY (project_id, branch_id, file_id, start_line)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_line_attr_effect ON source_line_attr(effect_id);

-- Worktree identity survives chat bindings and attached-root changes.
CREATE TABLE IF NOT EXISTS source_worktrees (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_id TEXT NOT NULL,
    toplevel TEXT NOT NULL,
    worktree_path TEXT NOT NULL,
    branch TEXT NOT NULL,
    base_branch TEXT NOT NULL,
    created_at TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT 'active' CHECK (state IN (
        -- codegen:SourceWorktreeState:start
        'active', 'retired'
        -- codegen:SourceWorktreeState:end
    )),
    kind TEXT NOT NULL DEFAULT 'linked' CHECK (kind IN (
        -- values:internal/gitrepo.CheckoutKind
        'primary', 'linked'
    )),
    available INTEGER NOT NULL DEFAULT 1 CHECK (available IN (0, 1)),
    managed INTEGER NOT NULL DEFAULT 0 CHECK (managed IN (0, 1)),
    common_dir TEXT NOT NULL DEFAULT '',
    admin_dir TEXT NOT NULL DEFAULT '',
    common_identity TEXT NOT NULL DEFAULT '',
    admin_identity TEXT NOT NULL DEFAULT '',
    worktree_identity TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    detached INTEGER NOT NULL DEFAULT 0 CHECK (detached IN (0, 1)),
    locked INTEGER NOT NULL DEFAULT 0 CHECK (locked IN (0, 1)),
    lock_reason TEXT NOT NULL DEFAULT '',
    prunable INTEGER NOT NULL DEFAULT 0 CHECK (prunable IN (0, 1)),
    prune_reason TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    retired_at TEXT NOT NULL DEFAULT '',
    superseded_by_id TEXT NOT NULL DEFAULT '',
    UNIQUE(project_id, id)
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_worktrees_live_path
    ON source_worktrees(project_id, repo_id, worktree_path) WHERE state = 'active';
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_worktrees_live_admin
    ON source_worktrees(project_id, repo_id, common_dir, admin_dir)
    WHERE state = 'active' AND common_dir != '' AND admin_dir != '';
CREATE INDEX IF NOT EXISTS idx_source_worktrees_project_repo
    ON source_worktrees(project_id, repo_id, state);

CREATE TABLE IF NOT EXISTS session_worktrees (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    worktree_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    FOREIGN KEY(project_id, worktree_id) REFERENCES source_worktrees(project_id, id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_session_worktrees_project ON session_worktrees(project_id);

CREATE TABLE IF NOT EXISTS source_worktree_usages (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_id TEXT NOT NULL,
    worktree_id TEXT NOT NULL,
    root_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    actor_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_id TEXT NOT NULL DEFAULT '',
    created_by_actor INTEGER NOT NULL DEFAULT 0 CHECK (created_by_actor IN (0, 1)),
    used_by_actor INTEGER NOT NULL DEFAULT 0 CHECK (used_by_actor IN (0, 1)),
    first_activity_id TEXT NOT NULL DEFAULT '',
    last_activity_id TEXT NOT NULL DEFAULT '',
    first_ts TEXT NOT NULL,
    last_ts TEXT NOT NULL,
    PRIMARY KEY (root_session_id, actor_session_id, worker_id, worktree_id),
    FOREIGN KEY (project_id, worktree_id) REFERENCES source_worktrees(project_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_worktree_usages_project_repo
    ON source_worktree_usages(project_id, repo_id);
CREATE INDEX IF NOT EXISTS idx_source_worktree_usages_actor
    ON source_worktree_usages(actor_session_id);

CREATE TABLE IF NOT EXISTS source_worktree_usage_receipts (
    root_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    activity_id TEXT NOT NULL,
    worktree_id TEXT NOT NULL,
    relation TEXT NOT NULL CHECK (relation IN (
        -- codegen:CheckoutUsageRelation:start
        'created', 'used'
        -- codegen:CheckoutUsageRelation:end
    )),
    actor_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_id TEXT NOT NULL,
    recorded_ts TEXT NOT NULL,
    PRIMARY KEY (root_session_id, activity_id, worktree_id, relation),
    FOREIGN KEY (project_id, worktree_id) REFERENCES source_worktrees(project_id, id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_worktree_usage_receipts_project
    ON source_worktree_usage_receipts(project_id, worktree_id);
CREATE INDEX IF NOT EXISTS idx_source_worktree_usage_receipts_actor
    ON source_worktree_usage_receipts(actor_session_id);

-- Denormalized project and root facts must match.
CREATE TRIGGER IF NOT EXISTS sessions_workspace_root_project_insert
BEFORE INSERT ON sessions
WHEN new.workspace_root_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.workspace_root_id AND project_id = new.project_id AND kind != 'outside'
)
BEGIN
    SELECT RAISE(ABORT, 'sessions workspace_root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS sessions_workspace_root_project_update
BEFORE UPDATE OF project_id, workspace_root_id ON sessions
WHEN new.workspace_root_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.workspace_root_id AND project_id = new.project_id AND kind != 'outside'
)
BEGIN
    SELECT RAISE(ABORT, 'sessions workspace_root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS sessions_parent_project_insert
BEFORE INSERT ON sessions
WHEN new.parent_session_id IS NOT NULL AND TRIM(new.parent_session_id) != '' AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.parent_session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'sessions parent_session_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS sessions_parent_project_update
BEFORE UPDATE OF project_id, parent_session_id ON sessions
WHEN new.parent_session_id IS NOT NULL AND TRIM(new.parent_session_id) != '' AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.parent_session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'sessions parent_session_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS workflow_runs_session_project_insert
BEFORE INSERT ON workflow_runs
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'workflow_runs project_id differs from session');
END;

CREATE TRIGGER IF NOT EXISTS workflow_runs_session_project_update
BEFORE UPDATE OF session_id, project_id ON workflow_runs
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'workflow_runs project_id differs from session');
END;

CREATE TRIGGER IF NOT EXISTS workflow_runs_parent_project_insert
BEFORE INSERT ON workflow_runs
WHEN new.parent_run_id IS NOT NULL AND TRIM(new.parent_run_id) != '' AND NOT EXISTS (
    SELECT 1 FROM workflow_runs WHERE id = new.parent_run_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'workflow_runs parent_run_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS workflow_runs_parent_project_update
BEFORE UPDATE OF project_id, parent_run_id ON workflow_runs
WHEN new.parent_run_id IS NOT NULL AND TRIM(new.parent_run_id) != '' AND NOT EXISTS (
    SELECT 1 FROM workflow_runs WHERE id = new.parent_run_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'workflow_runs parent_run_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS worker_jobs_workspace_root_project_insert
BEFORE INSERT ON worker_jobs
WHEN new.workspace_root_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.workspace_root_id AND project_id = new.project_id AND kind != 'outside'
)
BEGIN
    SELECT RAISE(ABORT, 'worker_jobs workspace_root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS worker_jobs_workspace_root_project_update
BEFORE UPDATE OF project_id, workspace_root_id ON worker_jobs
WHEN new.workspace_root_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.workspace_root_id AND project_id = new.project_id AND kind != 'outside'
)
BEGIN
    SELECT RAISE(ABORT, 'worker_jobs workspace_root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS file_briefings_root_project_insert
BEFORE INSERT ON file_briefings
WHEN NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.root_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'file_briefings root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS file_briefings_root_project_update
BEFORE UPDATE OF project_id, root_id ON file_briefings
WHEN NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.root_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'file_briefings root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS source_versions_root_project_insert
BEFORE INSERT ON source_versions
WHEN NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.root_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'source_versions root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS source_effects_root_project_insert
BEFORE INSERT ON source_effects
WHEN NOT EXISTS (
    SELECT 1 FROM project_roots WHERE id = new.root_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'source_effects root_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS source_versions_file_project_insert
BEFORE INSERT ON source_versions
WHEN NOT EXISTS (
    SELECT 1 FROM source_files WHERE id = new.file_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'source_versions file_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS source_effects_file_project_insert
BEFORE INSERT ON source_effects
WHEN NOT EXISTS (
    SELECT 1 FROM source_files WHERE id = new.file_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'source_effects file_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS session_worktrees_session_project_insert
BEFORE INSERT ON session_worktrees
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session_worktrees project_id differs from session');
END;

CREATE TRIGGER IF NOT EXISTS session_worktrees_session_project_update
BEFORE UPDATE OF session_id, project_id ON session_worktrees
WHEN NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'session_worktrees project_id differs from session');
END;

-- Project-scoped background inventory lifecycle.
CREATE TABLE IF NOT EXISTS source_inventory_state (
    branch_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    requested_generation INTEGER NOT NULL,
    completed_generation INTEGER NOT NULL DEFAULT -1,
    phase TEXT NOT NULL CHECK (phase IN (
        -- codegen:InventoryPhase.recorded:start
        'queued', 'scanning', 'ready', 'error'
        -- codegen:InventoryPhase.recorded:end
    )),
    file_count INTEGER NOT NULL DEFAULT 0 CHECK (file_count >= 0),
    requested_ts TEXT NOT NULL,
    started_ts TEXT NOT NULL DEFAULT '',
    completed_ts TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    requested_epoch TEXT NOT NULL DEFAULT '',
    completed_epoch TEXT NOT NULL DEFAULT '',
    snapshot_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, branch_id),
    CHECK (completed_generation <= requested_generation)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_inventory_snapshot
    ON source_inventory_state(snapshot_id) WHERE snapshot_id != '';

-- Immutable, content-addressed worktree publications.
-- Validation quality may upgrade from observed to exact.
CREATE TABLE IF NOT EXISTS source_snapshots (
    id TEXT PRIMARY KEY,
    roots_key TEXT NOT NULL,
    merkle_sha256 TEXT NOT NULL,
    file_count INTEGER NOT NULL CHECK (file_count >= 0),
    total_bytes INTEGER NOT NULL CHECK (total_bytes >= 0),
    capture_quality TEXT NOT NULL DEFAULT 'exact'
        CHECK (capture_quality IN (
            -- codegen:CaptureQuality.snapshot:start
            'exact', 'observed'
            -- codegen:CaptureQuality.snapshot:end
        )),
    created_ts TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_source_snapshots_roots_key
    ON source_snapshots(roots_key, created_ts);
CREATE INDEX IF NOT EXISTS idx_source_snapshots_created
    ON source_snapshots(created_ts, id);

-- One root's admitted files, independent of the root's location: the same
-- tree under two roots, or in a single-root and a multi-root publication,
-- is one manifest.
CREATE TABLE IF NOT EXISTS source_manifests (
    id TEXT PRIMARY KEY,
    entry_count INTEGER NOT NULL CHECK (entry_count >= 0),
    total_bytes INTEGER NOT NULL CHECK (total_bytes >= 0)
) STRICT;

-- Snapshot roots are part of a content-addressed identity: identical trees
-- share one snapshot across time, so observation-time facts (like a git
-- position) live on source_git_heads and checkpoints, never here.
CREATE TABLE IF NOT EXISTS source_snapshot_roots (
    snapshot_id TEXT NOT NULL REFERENCES source_snapshots(id) ON DELETE CASCADE,
    root_path TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    manifest_id TEXT NOT NULL REFERENCES source_manifests(id),
    PRIMARY KEY (snapshot_id, root_path)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_snapshot_roots_manifest
    ON source_snapshot_roots(manifest_id);

-- Content-defined runs of a manifest's entries in path order. Boundaries
-- follow the paths themselves, so a change rewrites the runs around it
-- rather than a share of the whole tree.
CREATE TABLE IF NOT EXISTS source_manifest_chunks (
    id TEXT PRIMARY KEY,
    content_id TEXT NOT NULL,
    entry_count INTEGER NOT NULL CHECK (entry_count > 0),
    total_bytes INTEGER NOT NULL CHECK (total_bytes >= 0),
    hashed_count INTEGER NOT NULL CHECK (hashed_count >= 0 AND hashed_count <= entry_count)
) STRICT;

-- A manifest's chunks keyed by the first path each holds, so a path or a
-- directory finds its chunks by range.
CREATE TABLE IF NOT EXISTS source_manifest_layout (
    manifest_id TEXT NOT NULL REFERENCES source_manifests(id) ON DELETE CASCADE,
    first_path TEXT NOT NULL,
    chunk_id TEXT NOT NULL REFERENCES source_manifest_chunks(id),
    PRIMARY KEY (manifest_id, first_path)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_manifest_layout_chunk
    ON source_manifest_layout(chunk_id);

-- One admitted file as a generation identified it. identity says where the
-- content id came from: 'index' is git's own blob id for a file clean against
-- the index, 'hashed' is a digest the host computed by reading the file, and
-- 'stat' is a file too large to hash, identified by its stat facts alone.
-- No bytes are copied for a manifest; a consumer that needs them reads git's
-- object store, the retained revision store, or the file itself.
CREATE TABLE IF NOT EXISTS source_manifest_entries (
    chunk_id TEXT NOT NULL REFERENCES source_manifest_chunks(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    sha256 TEXT NOT NULL DEFAULT '',
    git_oid TEXT NOT NULL DEFAULT '',
    identity TEXT NOT NULL CHECK (identity IN (
        -- values:internal/sourcesnapshot.Identity
        'index', 'hashed', 'stat'
    )),
    size INTEGER NOT NULL CHECK (size >= 0),
    mode INTEGER NOT NULL,
    modified_ns INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (chunk_id, path)
) STRICT, WITHOUT ROWID;

-- Entries a survey has admitted but not yet folded into chunks: the walk
-- meets files in directory order, and the build reads them back in path
-- order a page at a time.
CREATE TABLE IF NOT EXISTS source_manifest_staging (
    build_id TEXT NOT NULL,
    path TEXT NOT NULL,
    sha256 TEXT NOT NULL DEFAULT '',
    git_oid TEXT NOT NULL DEFAULT '',
    identity TEXT NOT NULL CHECK (identity IN (
        -- values:internal/sourcesnapshot.Identity
        'index', 'hashed', 'stat'
    )),
    size INTEGER NOT NULL CHECK (size >= 0),
    mode INTEGER NOT NULL,
    modified_ns INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (build_id, path)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS worker_baselines (
    id TEXT PRIMARY KEY,
    manifest_sha256 TEXT NOT NULL DEFAULT '' CHECK(manifest_sha256 = '' OR length(manifest_sha256) = 64),
    format_version INTEGER NOT NULL DEFAULT 1 CHECK(format_version > 0),
    job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS idx_worker_baselines_job ON worker_baselines(job_id);
CREATE INDEX IF NOT EXISTS idx_worker_baselines_created ON worker_baselines(created_at);

CREATE TABLE IF NOT EXISTS worker_baseline_objects (
    baseline_id TEXT NOT NULL REFERENCES worker_baselines(id) ON DELETE CASCADE,
    sha256 TEXT NOT NULL REFERENCES source_blob_objects(sha256),
    PRIMARY KEY (baseline_id, sha256)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_worker_baseline_objects_sha ON worker_baseline_objects(sha256);

CREATE TRIGGER IF NOT EXISTS clear_referenced_worker_baseline_blob
AFTER INSERT ON worker_baseline_objects
BEGIN
    DELETE FROM source_blob_reclaim_queue WHERE sha256 = NEW.sha256;
END;

CREATE TRIGGER IF NOT EXISTS queue_deleted_worker_baseline_blob
AFTER DELETE ON worker_baseline_objects
BEGIN
    INSERT OR IGNORE INTO source_blob_reclaim_queue (sha256)
    SELECT OLD.sha256
    WHERE EXISTS (SELECT 1 FROM source_blob_objects WHERE sha256 = OLD.sha256);
END;

-- Where a command's observation began: one file list per folder. It keeps the
-- contents the list names, so a file the command rewrites or removes still has a
-- before-image. Deleted when the window ends; after a stop of the app, a start
-- beyond the project stays until its folder has been compared.
-- path is a folder or file beyond the project, and empty for the attached roots.
-- snapshot_id is NULL for a folder that did not exist and for an exact file,
-- whose content file_sha256 names; an empty hash is a file that did not exist.
-- session_scratch is the chat's own folder, which its commands may record.
CREATE TABLE IF NOT EXISTS source_command_window_starts (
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
CREATE INDEX IF NOT EXISTS idx_source_command_window_starts_snapshot
    ON source_command_window_starts(snapshot_id) WHERE snapshot_id IS NOT NULL;

CREATE TRIGGER IF NOT EXISTS clear_referenced_source_version_blob
AFTER INSERT ON source_versions
WHEN NEW.content_sha256 != ''
BEGIN
    DELETE FROM source_blob_reclaim_queue WHERE sha256 = NEW.content_sha256;
END;

-- Naming the partial index's predicate lets each probe search it, not scan.
CREATE TRIGGER IF NOT EXISTS queue_deleted_source_version_blob
AFTER DELETE ON source_versions
WHEN OLD.content_sha256 != ''
BEGIN
    INSERT OR IGNORE INTO source_blob_reclaim_queue (sha256)
    SELECT OLD.content_sha256
    WHERE EXISTS (SELECT 1 FROM source_blob_objects WHERE sha256 = OLD.content_sha256)
      AND NOT EXISTS (SELECT 1 FROM source_versions WHERE content_sha256 = OLD.content_sha256 AND content_sha256 != '');
END;

-- Scope boundaries record policy exclusions; budget and I/O boundaries record coverage gaps.
CREATE TABLE IF NOT EXISTS source_snapshot_boundaries (
    snapshot_id TEXT NOT NULL REFERENCES source_snapshots(id) ON DELETE CASCADE,
    root_path TEXT NOT NULL,
    path TEXT NOT NULL,
    reason TEXT NOT NULL CHECK (reason IN (
        -- codegen:SourceWindowBoundaryReason:start
        'scope', 'directory_cap', 'subtree_cap', 'walk_budget', 'unreadable'
        -- codegen:SourceWindowBoundaryReason:end
    )),
    detail TEXT NOT NULL DEFAULT '',
    entries INTEGER NOT NULL DEFAULT 0 CHECK (entries >= 0),
    PRIMARY KEY (snapshot_id, root_path, path)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS source_snapshot_heads (
    roots_key TEXT PRIMARY KEY,
    snapshot_id TEXT NOT NULL REFERENCES source_snapshots(id) ON DELETE CASCADE,
    published_ts TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_snapshot_heads_published
    ON source_snapshot_heads(published_ts, roots_key);

-- Application transactions enqueue events without triggers.

-- Recoverable desired and lock publication.
-- Project directories identify operations; project_id attributes refreshes.
CREATE TABLE IF NOT EXISTS extension_operations (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL CHECK (scope IN (
        -- values:pkg/api.ExtensionsDesiredScope
        'device', 'project'
    )),
    project_dir TEXT,
    project_id TEXT REFERENCES projects(id) ON DELETE CASCADE,
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:ExtensionOperationStatus:start
        'prepared', 'files_applied'
        -- codegen:ExtensionOperationStatus:end
    )),
    plan_json TEXT NOT NULL CHECK (plan_json = '' OR json_valid(plan_json)),
    created_at TEXT NOT NULL,
    CHECK (
        (scope = 'device' AND project_dir IS NULL) OR
        (scope = 'project' AND project_dir IS NOT NULL)
    )
) STRICT;

CREATE INDEX IF NOT EXISTS idx_extension_operations_recovery
    ON extension_operations(status, created_at)
    WHERE status IN (
        -- codegen:ExtensionOperationStatus:start
        'prepared', 'files_applied'
        -- codegen:ExtensionOperationStatus:end
    );

-- Removal receipts survive the project they remove; interrupted work is never replayed.
CREATE TABLE IF NOT EXISTS project_removals (
    operation_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    request_json TEXT NOT NULL CHECK (json_valid(request_json)),
    result_json TEXT NOT NULL CHECK (json_valid(result_json)),
    settled INTEGER NOT NULL DEFAULT 0 CHECK (settled IN (0, 1)),
    created_at TEXT NOT NULL
) STRICT;

-- Command invocation receipts enforce idempotency.
CREATE TABLE IF NOT EXISTS command_invocations (
    operation_id TEXT PRIMARY KEY,
    input_digest TEXT NOT NULL,
    response_json TEXT NOT NULL CHECK (response_json = '' OR json_valid(response_json)),
    created_at TEXT NOT NULL
) STRICT;

-- === DURABLE VISUAL ARTIFACTS ===

-- One durable visual artifact with retained content-addressed bytes.
-- deleted_at preserves identity after explicit deletion.
CREATE TABLE IF NOT EXISTS artifacts (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    root_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    workflow_run_id TEXT REFERENCES workflow_runs(id) ON DELETE SET NULL,
    tool_call_id TEXT NOT NULL DEFAULT '',
    origin_message_id TEXT NOT NULL DEFAULT '',
    operation_id TEXT,
    natural_key TEXT,
    content_hash TEXT NOT NULL,
    retention_class TEXT NOT NULL DEFAULT 'artifact' CHECK(retention_class IN (
        -- codegen:ArtifactRetentionClass:start
        'artifact', 'recording'
        -- codegen:ArtifactRetentionClass:end
    )),
    byte_size INTEGER NOT NULL DEFAULT 0 CHECK (byte_size >= 0),
    stored_size INTEGER NOT NULL DEFAULT 0 CHECK (stored_size >= 0),
    mime TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN (
        -- values:pkg/api.VisualArtifactSource
        'render', 'capture', 'fetch', 'user', 'workspace'
    )),
    caption TEXT NOT NULL DEFAULT '',
    evidence_handle TEXT NOT NULL DEFAULT '',
    page_id TEXT NOT NULL DEFAULT '',
    perceive INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    recorded_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    deleted_at TEXT,
    deleted_reason TEXT,
    width INTEGER NOT NULL DEFAULT 0 CHECK (width >= 0),
    height INTEGER NOT NULL DEFAULT 0 CHECK (height >= 0)
) STRICT;

-- Retry receipts survive a crash between tombstoning metadata and unlinking a body.
CREATE TABLE IF NOT EXISTS artifact_gc_queue (
    project_id TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    stored_size INTEGER NOT NULL CHECK (stored_size >= 0),
    PRIMARY KEY(project_id, content_hash)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS artifact_gc_on_replace
AFTER UPDATE OF content_hash, deleted_at ON artifacts
WHEN OLD.deleted_at IS NULL AND (NEW.deleted_at IS NOT NULL OR NEW.content_hash != OLD.content_hash)
BEGIN
    INSERT INTO artifact_gc_queue(project_id,content_hash,stored_size)
    VALUES(OLD.project_id,OLD.content_hash,OLD.stored_size)
    ON CONFLICT(project_id,content_hash) DO UPDATE SET stored_size=excluded.stored_size;
END;
CREATE TRIGGER IF NOT EXISTS artifact_gc_on_delete
AFTER DELETE ON artifacts WHEN OLD.deleted_at IS NULL
BEGIN
    INSERT INTO artifact_gc_queue(project_id,content_hash,stored_size)
    VALUES(OLD.project_id,OLD.content_hash,OLD.stored_size)
    ON CONFLICT(project_id,content_hash) DO UPDATE SET stored_size=excluded.stored_size;
END;
CREATE TRIGGER IF NOT EXISTS code_scans_project_deleted
BEFORE DELETE ON projects
BEGIN
    -- A root another project still attaches keeps its scans.
    DELETE FROM code_scans WHERE canonical_path IN (
        SELECT path FROM project_roots WHERE project_id=OLD.id
        EXCEPT
        SELECT path FROM project_roots WHERE project_id<>OLD.id
    );
END;

CREATE TRIGGER IF NOT EXISTS artifact_gc_project_deleted
AFTER DELETE ON projects
BEGIN
    DELETE FROM artifact_gc_queue WHERE project_id=OLD.id;
END;

CREATE INDEX IF NOT EXISTS idx_artifacts_project_created ON artifacts(project_id, created_at, id);
CREATE INDEX IF NOT EXISTS idx_artifacts_root_session ON artifacts(root_session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id);
CREATE INDEX IF NOT EXISTS idx_artifacts_content_hash ON artifacts(project_id, content_hash);
CREATE INDEX IF NOT EXISTS idx_artifacts_workflow_run ON artifacts(workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_artifacts_evidence_handle ON artifacts(evidence_handle);

-- operation_id identifies a client action; natural_key identifies a live slot.
-- Deletion releases both identities while retaining the tombstone.
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_operation_id
    ON artifacts(project_id, operation_id) WHERE operation_id IS NOT NULL AND deleted_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_artifacts_natural_key
    ON artifacts(project_id, natural_key) WHERE natural_key IS NOT NULL AND deleted_at IS NULL;

CREATE TRIGGER IF NOT EXISTS artifacts_session_project_insert
BEFORE INSERT ON artifacts
WHEN new.session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'artifacts session_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS artifacts_session_project_update
BEFORE UPDATE OF session_id, project_id ON artifacts
WHEN new.session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'artifacts session_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS artifacts_root_session_project_insert
BEFORE INSERT ON artifacts
WHEN new.root_session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.root_session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'artifacts root_session_id outside project');
END;

CREATE TRIGGER IF NOT EXISTS artifacts_root_session_project_update
BEFORE UPDATE OF root_session_id, project_id ON artifacts
WHEN new.root_session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = new.root_session_id AND project_id = new.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'artifacts root_session_id outside project');
END;

-- Durable claims share the referrer's lifetime.
CREATE TABLE IF NOT EXISTS artifact_refs (
    id TEXT PRIMARY KEY,
    artifact_id TEXT NOT NULL REFERENCES artifacts(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:pkg/api.ArtifactReferenceKind
        'message_present', 'message_attachment', 'tool_result', 'project_cover'
    )),
    message_id TEXT REFERENCES messages(id) ON DELETE CASCADE,
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    tool_call_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_artifact_refs_artifact ON artifact_refs(artifact_id);
CREATE INDEX IF NOT EXISTS idx_artifact_refs_message ON artifact_refs(message_id);
CREATE INDEX IF NOT EXISTS idx_artifact_refs_project_kind ON artifact_refs(project_id, kind);

-- Queued writes remain separate from the snapshot being scanned.
CREATE TABLE IF NOT EXISTS scan_series (
    canonical_path TEXT NOT NULL,
    scanner_id TEXT NOT NULL,
    categories_json TEXT NOT NULL CHECK (json_valid(categories_json)),
    -- The full pass this scanner owes; a full target always belongs to one.
    desired_pass_id TEXT NOT NULL DEFAULT '',
    desired_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(desired_paths_json)),
    desired_trigger TEXT NOT NULL DEFAULT '',
    dirty_since_at TEXT NOT NULL DEFAULT '',
    due_at TEXT NOT NULL DEFAULT '',
    max_due_at TEXT NOT NULL DEFAULT '',
    dispatch_token TEXT NOT NULL DEFAULT '',
    -- Only the token holder renews this heartbeat; updated_at does not extend claims.
    claim_heartbeat_at TEXT NOT NULL DEFAULT '',
    dispatch_pass_id TEXT NOT NULL DEFAULT '',
    dispatch_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(dispatch_paths_json)),
    dispatch_trigger TEXT NOT NULL DEFAULT '',
    active_scan_id TEXT NOT NULL DEFAULT '',
    last_file_count INTEGER NOT NULL DEFAULT 0,
    last_started_at TEXT NOT NULL DEFAULT '',
    last_completed_at TEXT NOT NULL DEFAULT '',
    last_successful_scan_id TEXT NOT NULL DEFAULT '',
    last_covered_snapshot_id TEXT NOT NULL DEFAULT '',
    last_covered_execution_fingerprint TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    owes_from_order INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY (canonical_path, scanner_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_scan_series_due ON scan_series(due_at)
    WHERE due_at != '';
CREATE INDEX IF NOT EXISTS idx_scan_series_active ON scan_series(active_scan_id)
    WHERE active_scan_id != '';

-- Deltas compare against their base; full passes compare against open series findings.
-- finding_json preserves the last observed body after fixation. scan_id has no
-- foreign key because finding history outlives the observing scan's retention.
CREATE TABLE IF NOT EXISTS scan_finding_events (
    canonical_path TEXT NOT NULL,
    scanner_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    event TEXT NOT NULL CHECK (event IN (
        -- codegen:FindingEvent:start
        'introduced', 'fixed'
        -- codegen:FindingEvent:end
    )),
    snapshot_id TEXT NOT NULL,
    scan_id TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    finding_json TEXT NOT NULL CHECK (json_valid(finding_json)),
    PRIMARY KEY (canonical_path, scanner_id, fingerprint, event, snapshot_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_scan_finding_events_series_observed
    ON scan_finding_events(canonical_path, scanner_id, event, observed_at);
CREATE INDEX IF NOT EXISTS idx_scan_finding_events_observed
    ON scan_finding_events(observed_at);

-- Cache verified file results by execution, relative path, and content identity.
CREATE TABLE IF NOT EXISTS scan_blob_findings (
    execution_fingerprint TEXT NOT NULL,
    content_id TEXT NOT NULL,
    target_path TEXT NOT NULL,
    findings_json TEXT NOT NULL CHECK (json_valid(findings_json)),
    created_at TEXT NOT NULL,
    PRIMARY KEY (execution_fingerprint, content_id, target_path)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_scan_blob_findings_created
    ON scan_blob_findings(created_at);

-- One row per finding a project has held, projected from scan_finding_events
-- in the same transaction. Only open, reopened, and fixed are stored;
-- not_observed, unverified, and ignored are derived at read time.
CREATE TABLE IF NOT EXISTS scan_finding_ledger (
    canonical_path TEXT NOT NULL,
    scanner_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:FindingLedgerState.recorded:start
        'open', 'reopened', 'fixed'
        -- codegen:FindingLedgerState.recorded:end
    )),
    level TEXT NOT NULL DEFAULT 'unknown',
    -- Sort rank; lower is more severe.
    level_rank INTEGER NOT NULL,
    kind TEXT NOT NULL DEFAULT '',
    rule_id TEXT NOT NULL DEFAULT '',
    message TEXT NOT NULL DEFAULT '',
    uri TEXT NOT NULL DEFAULT '',
    start_line INTEGER NOT NULL DEFAULT 0,
    -- Space-joined advisory ids of one vulnerability, for exact-id lookup.
    advisory_ids TEXT NOT NULL DEFAULT '',
    hint_code TEXT NOT NULL DEFAULT '',
    first_seen_at TEXT NOT NULL,
    first_scan_id TEXT NOT NULL DEFAULT '',
    first_snapshot_id TEXT NOT NULL DEFAULT '',
    last_event_at TEXT NOT NULL,
    last_scan_id TEXT NOT NULL DEFAULT '',
    observations INTEGER NOT NULL DEFAULT 1 CHECK (observations > 0),
    -- Coverage and execution identity of the scan that stopped reporting the
    -- finding; read-time state derivation uses both.
    left_target_kind TEXT NOT NULL DEFAULT '',
    left_coverage TEXT NOT NULL DEFAULT '' CHECK (left_coverage = '' OR left_coverage IN (
        -- codegen:ScanCoverageStatus:start
        'complete', 'bounded', 'partial', 'unavailable'
        -- codegen:ScanCoverageStatus:end
    )),
    left_execution TEXT NOT NULL DEFAULT '',
    -- Cached ignore match, re-applied when the ignore file's digest changes.
    -- ignore_expires is a calendar day compared at read time.
    ignore_entry_id TEXT NOT NULL DEFAULT '',
    ignore_reason TEXT NOT NULL DEFAULT '',
    ignore_matched_on TEXT NOT NULL DEFAULT '',
    ignore_justification TEXT NOT NULL DEFAULT '',
    ignore_expires TEXT NOT NULL DEFAULT '',
    finding_json TEXT NOT NULL CHECK (json_valid(finding_json)),
    PRIMARY KEY (canonical_path, scanner_id, fingerprint)
) STRICT, WITHOUT ROWID;

-- Exact value identity is private metadata, never part of public SARIF.
CREATE TABLE IF NOT EXISTS scan_secret_identities (
    scan_id TEXT NOT NULL REFERENCES code_scans(id) ON DELETE CASCADE,
    finding_fingerprint TEXT NOT NULL,
    value_fingerprint TEXT NOT NULL,
    PRIMARY KEY (scan_id, finding_fingerprint, value_fingerprint)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_scan_secret_identity_finding
    ON scan_secret_identities(finding_fingerprint, scan_id);

CREATE INDEX IF NOT EXISTS idx_scan_finding_ledger_project
    ON scan_finding_ledger(canonical_path, state, level_rank);
CREATE INDEX IF NOT EXISTS idx_scan_finding_ledger_fingerprint
    ON scan_finding_ledger(canonical_path, fingerprint);

-- Digest of the ignore catalog last applied to the ledger; reads re-apply
-- when it differs.
CREATE TABLE IF NOT EXISTS scan_ignore_state (
    canonical_path TEXT NOT NULL,
    digest TEXT NOT NULL,
    applied_at TEXT NOT NULL,
    PRIMARY KEY (canonical_path)
) STRICT, WITHOUT ROWID;

-- Sweep lookup for rows screened before the secret evidence base last grew.
CREATE INDEX IF NOT EXISTS idx_messages_screen_generation
    ON messages(session_id, secret_screen_generation);

-- Foreign-key child indexes keep cascades bounded.
CREATE INDEX IF NOT EXISTS idx_approval_operations_session_fk ON approval_operations(session_id);
CREATE INDEX IF NOT EXISTS idx_artifact_refs_session_fk ON artifact_refs(session_id);
CREATE INDEX IF NOT EXISTS idx_blueprint_approvals_workflow_run_fk ON blueprint_approvals(workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_editor_documents_root_fk ON editor_documents(root_id);
CREATE INDEX IF NOT EXISTS idx_editor_documents_file_fk ON editor_documents(file_id);
CREATE INDEX IF NOT EXISTS idx_editor_mutations_document_fk ON editor_mutations(document_id);
CREATE INDEX IF NOT EXISTS idx_editor_mutations_project_fk ON editor_mutations(project_id);
CREATE INDEX IF NOT EXISTS idx_editor_mutations_root_fk ON editor_mutations(root_id);
CREATE INDEX IF NOT EXISTS idx_editor_mutations_file_fk ON editor_mutations(file_id);
CREATE INDEX IF NOT EXISTS idx_extension_operations_project_fk ON extension_operations(project_id);
CREATE INDEX IF NOT EXISTS idx_invocation_receipts_assistant_message_fk ON invocation_receipts(assistant_message_id);
CREATE INDEX IF NOT EXISTS idx_invocation_receipts_project_fk ON invocation_receipts(project_id);
CREATE INDEX IF NOT EXISTS idx_message_attachment_refs_project_blob ON message_attachment_refs(project_id, blob_id);
CREATE INDEX IF NOT EXISTS idx_message_spill_refs_project_path ON message_spill_refs(project_id, rel_path);
CREATE INDEX IF NOT EXISTS idx_compaction_spill_refs_project_path ON compaction_spill_refs(project_id, rel_path);
CREATE INDEX IF NOT EXISTS idx_pending_compaction_spill_refs_project_path ON pending_compaction_spill_refs(project_id, rel_path);
CREATE INDEX IF NOT EXISTS idx_project_promotions_root_fk ON project_promotions(root_id);
CREATE INDEX IF NOT EXISTS idx_prompt_attachment_admissions_project_blob ON prompt_attachment_admissions(project_id, blob_id);
CREATE INDEX IF NOT EXISTS idx_prompt_submissions_project_fk ON prompt_submissions(project_id);
CREATE INDEX IF NOT EXISTS idx_rewind_operations_session_fk ON rewind_operations(session_id);
CREATE INDEX IF NOT EXISTS idx_source_agent_presentations_file_fk ON source_agent_presentations(file_id);
CREATE INDEX IF NOT EXISTS idx_source_git_heads_root_fk ON source_git_heads(root_id);
CREATE INDEX IF NOT EXISTS idx_source_effects_after_version_fk ON source_effects(after_version_id);
CREATE INDEX IF NOT EXISTS idx_source_effects_before_version_fk ON source_effects(before_version_id);
CREATE INDEX IF NOT EXISTS idx_source_line_attr_file_fk ON source_line_attr(file_id);
CREATE INDEX IF NOT EXISTS idx_source_line_attr_project_fk ON source_line_attr(project_id);
CREATE INDEX IF NOT EXISTS idx_source_mutations_project_fk ON source_mutations(project_id);
CREATE INDEX IF NOT EXISTS idx_source_presentation_watermarks_effect_fk ON source_presentation_watermarks(displayed_effect_id);
CREATE INDEX IF NOT EXISTS idx_source_presentation_watermarks_file_fk ON source_presentation_watermarks(file_id);
CREATE INDEX IF NOT EXISTS idx_source_snapshot_heads_snapshot_fk ON source_snapshot_heads(snapshot_id);
CREATE INDEX IF NOT EXISTS idx_source_versions_derived_fk ON source_versions(derived_from_version_id);
CREATE INDEX IF NOT EXISTS idx_source_versions_parent_fk ON source_versions(parent_version_id);
CREATE INDEX IF NOT EXISTS idx_source_versions_project_fk ON source_versions(project_id);
CREATE INDEX IF NOT EXISTS idx_workflow_start_operations_run_fk ON workflow_start_operations(workflow_run_id);
CREATE INDEX IF NOT EXISTS idx_workflow_start_operations_session_fk ON workflow_start_operations(session_id);
CREATE INDEX IF NOT EXISTS idx_model_outputs_project_fk ON model_outputs(project_id);
CREATE INDEX IF NOT EXISTS idx_evidence_records_project_fk ON evidence_records(project_id);
-- content_blob_objects needs no plain project_id index: idx_content_blob_objects_project_tier
-- already covers it. model_outputs/evidence_records lack that cover — their
-- project_id indexes above are partial — so these two stay required.
CREATE INDEX IF NOT EXISTS idx_workflow_verdict_operations_run_fk ON workflow_verdict_operations(run_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_checkpoints_turn_boundary
    ON source_checkpoints(project_id, session_id, turn) WHERE kind = 'turn';

-- Only selected scanner series contribute to the project ledger.
CREATE VIEW IF NOT EXISTS scan_finding_ledger_view AS
SELECT
    ledger.canonical_path, ledger.scanner_id, ledger.fingerprint,
    ledger.level, ledger.level_rank, ledger.kind, ledger.rule_id, ledger.message,
    ledger.uri, ledger.start_line, ledger.advisory_ids, ledger.hint_code,
    ledger.first_seen_at, ledger.first_scan_id, ledger.first_snapshot_id,
    ledger.last_event_at, ledger.last_scan_id, ledger.observations,
    ledger.left_coverage, ledger.left_execution, ledger.finding_json,
    ledger.ignore_entry_id, ledger.ignore_reason, ledger.ignore_matched_on,
    ledger.ignore_justification, ledger.ignore_expires,
    series.last_completed_at AS series_completed_at,
    series.last_covered_execution_fingerprint AS series_execution,
    CAST(CASE
        WHEN ledger.state IN (
            -- codegen:FindingLedgerState.present:start
            'open', 'reopened'
            -- codegen:FindingLedgerState.present:end
        ) AND ledger.ignore_entry_id != ''
             AND (ledger.ignore_expires = '' OR ledger.ignore_expires > date('now')) THEN 'ignored'
        WHEN ledger.state IN (
            -- codegen:FindingLedgerState.present:start
            'open', 'reopened'
            -- codegen:FindingLedgerState.present:end
        ) THEN ledger.state
        WHEN ledger.left_execution != ''
             AND series.last_covered_execution_fingerprint != ''
             AND ledger.left_execution != series.last_covered_execution_fingerprint THEN 'unverified'
        WHEN ledger.left_target_kind = 'paths'
             AND ledger.left_coverage IN (
                 -- codegen:ScanCoverageStatus.establishes_absence:start
                 'complete', 'bounded'
                 -- codegen:ScanCoverageStatus.establishes_absence:end
             ) THEN 'fixed'
        WHEN ledger.left_coverage = 'complete' THEN 'fixed'
        WHEN ledger.left_coverage IN (
                 -- codegen:ScanCoverageStatus.incomplete_observation:start
                 'bounded', 'partial'
                 -- codegen:ScanCoverageStatus.incomplete_observation:end
             ) THEN 'not_observed'
        WHEN ledger.left_coverage = '' OR ledger.left_coverage = 'unavailable' THEN 'unverified'
    END AS TEXT) AS ledger_state
FROM scan_finding_ledger AS ledger
JOIN scan_series AS series
  ON series.canonical_path = ledger.canonical_path
 AND series.scanner_id = ledger.scanner_id;

CREATE INDEX IF NOT EXISTS idx_evidence_records_untrusted ON evidence_records(session_id) WHERE marks_untrusted = 1 AND superseded_by IS NULL;
CREATE INDEX IF NOT EXISTS idx_sessions_root_live_id ON sessions(workspace_root_id, project_id, id) WHERE archived_at IS NULL;

-- Applied transformations are recorded only for upgraded installations.
CREATE TABLE schema_migrations (
    id TEXT PRIMARY KEY,
    checksum TEXT NOT NULL,
    from_revision INTEGER NOT NULL CHECK (from_revision > 0),
    to_revision INTEGER NOT NULL UNIQUE CHECK (to_revision = from_revision + 1),
    applied_at TEXT NOT NULL
) STRICT;

-- Rewind manifests and reference ownership share the durable transaction.
CREATE TABLE IF NOT EXISTS checkpoint_anchors (
 session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 anchor_id TEXT NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 root_key TEXT NOT NULL,
 sealed_at TEXT NOT NULL,
 manifest_json TEXT NOT NULL CHECK(json_valid(manifest_json)),
 pruned_at TEXT NOT NULL DEFAULT '',
 prune_reason TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(session_id, anchor_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_checkpoint_age ON checkpoint_anchors(sealed_at, session_id, anchor_id) WHERE pruned_at = '';
CREATE INDEX IF NOT EXISTS idx_checkpoint_project ON checkpoint_anchors(project_id);
CREATE TABLE IF NOT EXISTS checkpoint_object_refs (
 session_id TEXT NOT NULL,
 anchor_id TEXT NOT NULL,
 path TEXT NOT NULL,
 sha256 TEXT NOT NULL REFERENCES source_blob_objects(sha256),
 original_size INTEGER NOT NULL CHECK(original_size >= 0),
 mode INTEGER NOT NULL,
 PRIMARY KEY(session_id, anchor_id, path),
 FOREIGN KEY(session_id, anchor_id) REFERENCES checkpoint_anchors(session_id, anchor_id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_checkpoint_object_sha ON checkpoint_object_refs(sha256);
CREATE TRIGGER IF NOT EXISTS checkpoint_object_release AFTER DELETE ON checkpoint_object_refs BEGIN
 INSERT OR IGNORE INTO source_blob_reclaim_queue(sha256) VALUES (OLD.sha256);
END;
CREATE TRIGGER IF NOT EXISTS checkpoint_object_claim AFTER INSERT ON checkpoint_object_refs BEGIN
 DELETE FROM source_blob_reclaim_queue WHERE sha256 = NEW.sha256;
END;

CREATE TABLE IF NOT EXISTS history_protections (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
 owner_id TEXT PRIMARY KEY,
 protected INTEGER NOT NULL CHECK(protected IN (0,1))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_history_protection_project ON history_protections(project_id);
CREATE INDEX IF NOT EXISTS idx_history_protection_session ON history_protections(session_id);
CREATE TABLE IF NOT EXISTS history_storage_clock (
 id INTEGER PRIMARY KEY CHECK(id = 1), generation INTEGER NOT NULL
) STRICT;
INSERT OR IGNORE INTO history_storage_clock(id,generation) VALUES(1,1);
CREATE TRIGGER IF NOT EXISTS history_clock_history_protections_insert AFTER INSERT ON history_protections BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_history_protections_update AFTER UPDATE ON history_protections BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_history_protections_delete AFTER DELETE ON history_protections BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_anchors_insert AFTER INSERT ON checkpoint_anchors BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_anchors_update AFTER UPDATE ON checkpoint_anchors BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_anchors_delete AFTER DELETE ON checkpoint_anchors BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_object_refs_insert AFTER INSERT ON checkpoint_object_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_object_refs_update AFTER UPDATE ON checkpoint_object_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoint_object_refs_delete AFTER DELETE ON checkpoint_object_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifacts_insert AFTER INSERT ON artifacts BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifacts_update AFTER UPDATE ON artifacts BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifacts_delete AFTER DELETE ON artifacts BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifact_refs_insert AFTER INSERT ON artifact_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifact_refs_update AFTER UPDATE ON artifact_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_artifact_refs_delete AFTER DELETE ON artifact_refs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_versions_insert AFTER INSERT ON source_versions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_versions_update AFTER UPDATE ON source_versions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_versions_delete AFTER DELETE ON source_versions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_sessions_insert AFTER INSERT ON sessions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_sessions_update AFTER UPDATE ON sessions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_sessions_delete AFTER DELETE ON sessions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_jobs_insert AFTER INSERT ON worker_jobs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_jobs_update AFTER UPDATE ON worker_jobs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_jobs_delete AFTER DELETE ON worker_jobs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_workflow_runs_insert AFTER INSERT ON workflow_runs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_workflow_runs_update AFTER UPDATE ON workflow_runs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_workflow_runs_delete AFTER DELETE ON workflow_runs BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_rewind_operations_insert AFTER INSERT ON rewind_operations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_rewind_operations_update AFTER UPDATE ON rewind_operations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_rewind_operations_delete AFTER DELETE ON rewind_operations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS queue_pruned_source_version AFTER UPDATE OF capture_state ON source_versions
WHEN OLD.capture_state = 'stored' AND NEW.capture_state != 'stored' AND OLD.content_sha256 != '' BEGIN
 INSERT OR IGNORE INTO source_blob_reclaim_queue(sha256) SELECT OLD.content_sha256 WHERE EXISTS(SELECT 1 FROM source_blob_objects WHERE sha256 = OLD.content_sha256);
END;

-- Projects history retention must not prune: something in them is running or
-- unsettled. The status sets come from their vocabularies' groups.
CREATE VIEW IF NOT EXISTS history_busy_projects AS
 SELECT project_id FROM sessions WHERE status IN (
  -- codegen:SessionStatus.working:start
  'preparing', 'busy'
  -- codegen:SessionStatus.working:end
 )
 UNION SELECT project_id FROM prompt_submissions WHERE status IN (
     -- codegen:PromptSubmissionStatus.pending:start
     'queued', 'running'
     -- codegen:PromptSubmissionStatus.pending:end
 )
 UNION SELECT project_id FROM source_mutations WHERE status IN (
     -- codegen:SourceMutationStatus.holds_project:start
     'prepared', 'file_applied', 'diverged'
     -- codegen:SourceMutationStatus.holds_project:end
 )
 UNION SELECT project_id FROM editor_mutations WHERE status IN (
     -- codegen:EditorMutationStatus.holds_document:start
     'prepared', 'file_applied', 'conflict'
     -- codegen:EditorMutationStatus.holds_document:end
 )
 UNION SELECT project_id FROM editor_documents WHERE dirty=1 OR diverged=1 OR held_agent_version_id!=''
 UNION SELECT project_id FROM worker_jobs WHERE status NOT IN (
  -- codegen:WorkerStatus.terminal:start
  'complete', 'failed', 'canceled'
  -- codegen:WorkerStatus.terminal:end
 ) OR merge_status IN (
  -- codegen:WorkerMergeStatus.in_flight:start
  'pending', 'applying', 'rebasing'
  -- codegen:WorkerMergeStatus.in_flight:end
 )
 UNION SELECT project_id FROM workflow_runs WHERE status IN (
  -- codegen:WorkflowRunStatus.active:start
  'running', 'paused', 'paused_on_child'
  -- codegen:WorkflowRunStatus.active:end
 )
 UNION SELECT s.project_id FROM pending_checkpoint_scopes p JOIN sessions s ON s.id = p.session_id
 UNION SELECT s.project_id FROM rewind_operations r JOIN sessions s ON s.id = r.session_id WHERE r.status IN (
     -- codegen:RewindStatus.holds_project:start
     'prepared', 'applying', 'files_applied', 'diverged'
     -- codegen:RewindStatus.holds_project:end
 );
CREATE INDEX IF NOT EXISTS idx_source_manifest_entries_sha ON source_manifest_entries(sha256) WHERE sha256 != '';

CREATE TABLE IF NOT EXISTS history_pruned_bodies (
 class TEXT NOT NULL, owner_id TEXT NOT NULL, project_id TEXT NOT NULL,
 pruned_at TEXT NOT NULL, reason TEXT NOT NULL,
 PRIMARY KEY(class,owner_id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS history_clock_llm_calls_insert AFTER INSERT ON llm_calls BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_llm_calls_update AFTER UPDATE ON llm_calls BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_llm_calls_delete AFTER DELETE ON llm_calls BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_code_scans_insert AFTER INSERT ON code_scans BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_code_scans_update AFTER UPDATE ON code_scans BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_code_scans_delete AFTER DELETE ON code_scans BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoints_insert AFTER INSERT ON checkpoints BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoints_update AFTER UPDATE ON checkpoints BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_checkpoints_delete AFTER DELETE ON checkpoints BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_manifest_chunks_insert AFTER INSERT ON source_manifest_chunks BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_manifest_chunks_delete AFTER DELETE ON source_manifest_chunks BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_baseline_objects_insert AFTER INSERT ON worker_baseline_objects BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_baseline_objects_update AFTER UPDATE ON worker_baseline_objects BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_worker_baseline_objects_delete AFTER DELETE ON worker_baseline_objects BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_prompt_submissions_insert AFTER INSERT ON prompt_submissions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_prompt_submissions_update AFTER UPDATE ON prompt_submissions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_prompt_submissions_delete AFTER DELETE ON prompt_submissions BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_source_mutations_insert AFTER INSERT ON source_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_source_mutations_update AFTER UPDATE ON source_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_source_mutations_delete AFTER DELETE ON source_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_mutations_insert AFTER INSERT ON editor_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_mutations_update AFTER UPDATE ON editor_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_mutations_delete AFTER DELETE ON editor_mutations BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_documents_insert AFTER INSERT ON editor_documents BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_documents_update AFTER UPDATE ON editor_documents BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_editor_documents_delete AFTER DELETE ON editor_documents BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;




CREATE TRIGGER IF NOT EXISTS history_clock_scan_series_insert AFTER INSERT ON scan_series BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_scan_series_update AFTER UPDATE ON scan_series BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_scan_series_delete AFTER DELETE ON scan_series BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_session_scan_bindings_insert AFTER INSERT ON session_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_session_scan_bindings_update AFTER UPDATE ON session_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_session_scan_bindings_delete AFTER DELETE ON session_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_workflow_scan_bindings_insert AFTER INSERT ON workflow_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_workflow_scan_bindings_update AFTER UPDATE ON workflow_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_workflow_scan_bindings_delete AFTER DELETE ON workflow_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_assessment_scan_bindings_insert AFTER INSERT ON assessment_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_assessment_scan_bindings_update AFTER UPDATE ON assessment_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS history_clock_assessment_scan_bindings_delete AFTER DELETE ON assessment_scan_bindings BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE TRIGGER IF NOT EXISTS queue_deleted_manifest_source_blob AFTER DELETE ON source_manifest_entries
WHEN OLD.sha256 != '' BEGIN
 INSERT OR IGNORE INTO source_blob_reclaim_queue(sha256) SELECT OLD.sha256 WHERE EXISTS(SELECT 1 FROM source_blob_objects WHERE sha256=OLD.sha256);
END;

CREATE VIEW IF NOT EXISTS source_effect_authors AS
SELECT ec.effect_id,c.project_id,c.id AS contribution_id,c.origin,c.session_id,c.turn,
       COALESCE(c.person_id,'') AS person_id,c.tool_call_id,c.tool_name,c.job_id,COALESCE(s.title,'') AS actor_label,c.created_at AS created_ts
FROM source_effect_contributions ec JOIN source_text_contributions c ON c.id=ec.contribution_id
LEFT JOIN sessions s ON s.id=c.session_id
UNION ALL
SELECT e.id,e.project_id,'' AS contribution_id,o.origin,o.session_id,o.turn,
       COALESCE(o.person_id,'') AS person_id,o.tool_call_id,o.tool_name,o.job_id,
       COALESCE(NULLIF(s.title,''),o.actor_label) AS actor_label,e.created_ts
FROM source_effects e JOIN source_operations o ON o.id=e.operation_id
LEFT JOIN sessions s ON s.id=o.session_id
WHERE NOT EXISTS (SELECT 1 FROM source_effect_contributions ec WHERE ec.effect_id=e.id);

-- Entries are paged independently of mutation receipts and retained blob bodies.
CREATE TABLE IF NOT EXISTS source_recovery_entries (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    recovery_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    path TEXT NOT NULL,
    mode INTEGER NOT NULL,
    sha256 TEXT NOT NULL DEFAULT '',
    link TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(project_id, recovery_id, ordinal),
    UNIQUE(project_id, recovery_id, path)
) STRICT, WITHOUT ROWID;

-- Complete lifecycle recovery content remains independent of OS Trash access.
CREATE TABLE IF NOT EXISTS source_recovery_objects (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    recovery_id TEXT NOT NULL,
    sha256 TEXT NOT NULL REFERENCES source_blob_objects(sha256),
    PRIMARY KEY(project_id, recovery_id, sha256)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_source_recovery_objects_sha ON source_recovery_objects(sha256);
CREATE TRIGGER IF NOT EXISTS source_recovery_objects_insert AFTER INSERT ON source_recovery_objects BEGIN
    DELETE FROM source_blob_reclaim_queue WHERE sha256 = NEW.sha256;
    UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1;
END;
CREATE TRIGGER IF NOT EXISTS source_recovery_objects_delete AFTER DELETE ON source_recovery_objects BEGIN
    INSERT OR IGNORE INTO source_blob_reclaim_queue(sha256) VALUES (OLD.sha256);
    UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1;
END;

-- Released claims enqueue manifests for bounded background reclamation.
CREATE INDEX idx_source_history_recovery_undo ON source_history_entries(project_id, json_extract(undo_plan_json, '$.recovery_id'));
CREATE INDEX idx_source_history_recovery_redo ON source_history_entries(project_id, json_extract(redo_plan_json, '$.recovery_id'));
CREATE INDEX idx_source_mutations_recovery_claim ON source_mutations(project_id, json_extract(NULLIF(plan_json,''), '$.recovery_id'))
WHERE status IN (
    -- codegen:SourceMutationStatus.recovery_claim:start
    'prepared', 'file_applied', 'failed', 'diverged'
    -- codegen:SourceMutationStatus.recovery_claim:end
);

CREATE TABLE source_recovery_reclaim_queue (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    recovery_id TEXT NOT NULL,
    PRIMARY KEY (project_id, recovery_id)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER source_recovery_entries_reclaim_insert AFTER INSERT ON source_recovery_entries BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT NEW.project_id,NEW.recovery_id WHERE NEW.recovery_id IS NOT NULL AND NEW.recovery_id != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=NEW.project_id);
END;
CREATE TRIGGER source_recovery_objects_reclaim_insert AFTER INSERT ON source_recovery_objects BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT NEW.project_id,NEW.recovery_id WHERE NEW.recovery_id IS NOT NULL AND NEW.recovery_id != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=NEW.project_id);
END;
CREATE TRIGGER source_history_recovery_delete AFTER DELETE ON source_history_entries BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(OLD.undo_plan_json, '$.recovery_id') WHERE json_extract(OLD.undo_plan_json, '$.recovery_id') IS NOT NULL AND json_extract(OLD.undo_plan_json, '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(OLD.redo_plan_json, '$.recovery_id') WHERE json_extract(OLD.redo_plan_json, '$.recovery_id') IS NOT NULL AND json_extract(OLD.redo_plan_json, '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
END;
CREATE TRIGGER source_history_recovery_update AFTER UPDATE OF project_id,undo_plan_json,redo_plan_json ON source_history_entries BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(OLD.undo_plan_json, '$.recovery_id') WHERE json_extract(OLD.undo_plan_json, '$.recovery_id') IS NOT NULL AND json_extract(OLD.undo_plan_json, '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(OLD.redo_plan_json, '$.recovery_id') WHERE json_extract(OLD.redo_plan_json, '$.recovery_id') IS NOT NULL AND json_extract(OLD.redo_plan_json, '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
END;
CREATE TRIGGER source_mutation_recovery_retired AFTER DELETE ON source_mutations BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,OLD.id WHERE OLD.id IS NOT NULL AND OLD.id != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') WHERE json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') IS NOT NULL AND json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
END;
CREATE TRIGGER source_mutation_recovery_changed AFTER UPDATE OF project_id,status,plan_json ON source_mutations BEGIN
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,OLD.id WHERE OLD.id IS NOT NULL AND OLD.id != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
    INSERT OR IGNORE INTO source_recovery_reclaim_queue(project_id,recovery_id)
    SELECT OLD.project_id,json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') WHERE json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') IS NOT NULL AND json_extract(NULLIF(OLD.plan_json,''), '$.recovery_id') != ''
      AND EXISTS (SELECT 1 FROM projects WHERE id=OLD.project_id);
END;

CREATE TABLE worker_prerequisites (
    worker_job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    prerequisite_id TEXT NOT NULL REFERENCES worker_jobs(id),
    PRIMARY KEY (worker_job_id, prerequisite_id),
    CHECK (worker_job_id != prerequisite_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_prerequisites_upstream ON worker_prerequisites(prerequisite_id);
CREATE TRIGGER IF NOT EXISTS history_clock_source_directories_insert AFTER INSERT ON source_directories BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_directories_update AFTER UPDATE ON source_directories BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_directories_delete AFTER DELETE ON source_directories BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_head_entries_insert AFTER INSERT ON source_head_entries BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_head_entries_update AFTER UPDATE ON source_head_entries BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;
CREATE TRIGGER IF NOT EXISTS history_clock_source_head_entries_delete AFTER DELETE ON source_head_entries BEGIN UPDATE history_storage_clock SET generation = generation + 1 WHERE id = 1; END;

CREATE INDEX IF NOT EXISTS idx_source_directories_project ON source_directories(project_id);
CREATE INDEX IF NOT EXISTS idx_source_head_entries_directory ON source_head_entries(directory_id, name);

CREATE TABLE workflow_review_subjects (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    phase TEXT NOT NULL,
    revision TEXT NOT NULL,
    subject_json TEXT NOT NULL CHECK (json_valid(subject_json)),
    UNIQUE (run_id, phase, revision)
) STRICT;
CREATE TABLE workflow_review_assignments (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    subject_id TEXT NOT NULL REFERENCES workflow_review_subjects(id) ON DELETE CASCADE,
    phase TEXT NOT NULL,
    work_id TEXT NOT NULL,
    agent TEXT NOT NULL,
    binding_json TEXT NOT NULL CHECK (json_valid(binding_json))
) STRICT;
CREATE INDEX idx_workflow_review_assignments_run ON workflow_review_assignments(run_id, phase, id);
CREATE INDEX idx_workflow_review_assignments_subject ON workflow_review_assignments(subject_id);

CREATE TRIGGER workflow_review_worker_insert AFTER INSERT ON worker_jobs
WHEN NEW.workflow_run_id IS NOT NULL
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=NEW.workflow_run_id; END;
CREATE TRIGGER workflow_review_worker_update AFTER UPDATE OF status,result_json ON worker_jobs
WHEN NEW.workflow_run_id IS NOT NULL AND (OLD.status IS NOT NEW.status OR OLD.result_json IS NOT NEW.result_json)
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=NEW.workflow_run_id; END;
CREATE TRIGGER workflow_review_worker_delete AFTER DELETE ON worker_jobs
WHEN OLD.workflow_run_id IS NOT NULL
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=OLD.workflow_run_id; END;
CREATE TRIGGER workflow_review_scan_bind AFTER INSERT ON workflow_scan_bindings
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=NEW.workflow_run_id; END;
CREATE TRIGGER workflow_review_scan_unbind AFTER DELETE ON workflow_scan_bindings
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id=OLD.workflow_run_id; END;
CREATE TRIGGER workflow_review_scan_update AFTER UPDATE OF status,result_json,source_snapshot_id ON code_scans
WHEN OLD.status IS NOT NEW.status OR OLD.result_json IS NOT NEW.result_json OR OLD.source_snapshot_id IS NOT NEW.source_snapshot_id
BEGIN UPDATE workflow_runs SET review_revision=review_revision+1 WHERE id IN (SELECT workflow_run_id FROM workflow_scan_bindings WHERE scan_id=NEW.id); END;

-- A worker ties a child session's jobs together under one name in its
-- coordinator's session. Roster states derive from these records and the jobs.
-- charter_json is the worker's task charter, the one source of its goal and
-- of every rendering of its assignment; criteria_json holds the typed criteria
-- the host evaluates at closeout.
CREATE TABLE workers (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64 AND name = trim(name)),
    agent_type TEXT NOT NULL CHECK (agent_type != ''),
    scope_mode TEXT NOT NULL CHECK (scope_mode IN (
        -- codegen:TaskScopeMode:start
        'read', 'write'
        -- codegen:TaskScopeMode:end
    )),
    charter_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(charter_json)),
    child_session_id TEXT UNIQUE REFERENCES sessions(id) ON DELETE SET NULL,
    delegation_id TEXT,
    leg_id TEXT,
    workflow_run_id TEXT REFERENCES workflow_runs(id) ON DELETE SET NULL,
    workflow_phase TEXT NOT NULL DEFAULT '',
    workflow_work_id TEXT NOT NULL DEFAULT '',
    blueprint_path TEXT NOT NULL DEFAULT '',
    blueprint_revision TEXT NOT NULL DEFAULT '',
    base_sha TEXT NOT NULL DEFAULT '',
    files_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(files_json)),
    criteria_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(criteria_json)),
    closed_at TEXT,
    closed_reason TEXT NOT NULL DEFAULT '',
    next_round_ordinal INTEGER NOT NULL DEFAULT 1 CHECK (next_round_ordinal > 0),
    next_message_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_message_seq > 0),
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    results_ahead INTEGER NOT NULL DEFAULT 8 CHECK (results_ahead >= 0),
    -- Whether its assignment holds text copied from saved rows, or from text
    -- this app did not author.
    text_copied INTEGER NOT NULL DEFAULT 0 CHECK (text_copied IN (0, 1)),
    UNIQUE (session_id, name),
    CHECK ((closed_at IS NULL) = (closed_reason = '')),
    CHECK ((leg_id IS NULL) OR (delegation_id IS NOT NULL)),
    CHECK (workflow_run_id IS NOT NULL OR (workflow_phase = '' AND (workflow_work_id = '' OR blueprint_path != '')))
) STRICT;

CREATE UNIQUE INDEX idx_workers_workflow_work
    ON workers(workflow_run_id, workflow_phase, workflow_work_id)
    WHERE workflow_run_id IS NOT NULL AND workflow_work_id != '' AND closed_at IS NULL;
CREATE UNIQUE INDEX idx_workers_blueprint_work
    ON workers(session_id, blueprint_path, workflow_work_id)
    WHERE blueprint_path != '' AND workflow_work_id != '' AND closed_at IS NULL;
CREATE INDEX idx_workers_workflow_run ON workers(workflow_run_id);
CREATE INDEX idx_workers_session_blueprint ON workers(session_id, blueprint_path) WHERE blueprint_path != '';
CREATE INDEX idx_workers_project ON workers(project_id, created_at, id);

-- A worker's child session is a child of its coordinator's session.
CREATE TRIGGER workers_child_binding_insert BEFORE INSERT ON workers
WHEN NEW.child_session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = NEW.child_session_id AND parent_session_id = NEW.session_id
)
BEGIN SELECT RAISE(ABORT, 'worker child session belongs to another session'); END;
CREATE TRIGGER workers_child_binding_update BEFORE UPDATE OF child_session_id, session_id ON workers
WHEN NEW.child_session_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM sessions WHERE id = NEW.child_session_id AND parent_session_id = NEW.session_id
)
BEGIN SELECT RAISE(ABORT, 'worker child session belongs to another session'); END;
CREATE TRIGGER workers_identity_immutable BEFORE UPDATE OF id, project_id, session_id, name, operation_id, created_at ON workers
BEGIN SELECT RAISE(ABORT, 'worker identity is immutable'); END;
-- A deleted workflow run clears run and phase bindings while keeping standalone
-- blueprint task identifiers intact.
CREATE TRIGGER workers_workflow_run_deleted BEFORE DELETE ON workflow_runs
BEGIN
    UPDATE workers
    SET workflow_run_id = NULL,
        workflow_phase = '',
        workflow_work_id = CASE WHEN blueprint_path != '' THEN workflow_work_id ELSE '' END
    WHERE workflow_run_id = OLD.id;
END;

-- One job per round. A round is unsettled until its job settles; a suspended
-- decision job is unsettled.
CREATE TABLE worker_rounds (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal > 0),
    job_id TEXT NOT NULL UNIQUE REFERENCES worker_jobs(id) ON DELETE CASCADE,
    instruction_first_seq INTEGER,
    instruction_last_seq INTEGER,
    execution_target TEXT NOT NULL CHECK (execution_target IN (
        -- values:pkg/api.ExecutionTarget
        'local', 'runner'
    )),
    review_subject_json TEXT NOT NULL DEFAULT '' CHECK (review_subject_json = '' OR json_valid(review_subject_json)),
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    created_at TEXT NOT NULL,
    settled_at TEXT,
    checkpoint_id TEXT,
    -- Null is unknown. An empty ID means the prepared base itself.
    start_checkpoint_id TEXT,
    preparation_generation INTEGER NOT NULL DEFAULT 0 CHECK (preparation_generation >= 0),
    -- Capture sole use at upgrade, before a second job can release its reference.
    legacy_folder_holders INTEGER CHECK (legacy_folder_holders >= 0),
    -- The worker's standing brief when the round was admitted, after any change the admission made.
    brief TEXT NOT NULL DEFAULT '',
    -- What caused this round to start: dispatch, instruction, or continuation.
    started_by TEXT NOT NULL DEFAULT 'dispatch' CHECK (started_by IN (
        -- codegen:WorkerRoundStartedBy:start
        'dispatch', 'instruction', 'continuation'
        -- codegen:WorkerRoundStartedBy:end
    )),
    -- The round ordinal admitted in this round's settlement; NULL when none was admitted.
    next_round INTEGER,
    -- Why a next round called for at settlement was not admitted; '' when none was refused.
    next_refused TEXT NOT NULL DEFAULT '' CHECK (next_refused IN ('',
        -- codegen:WorkerRoundNextRefused:start
        'spend_limit', 'workflow_stopped', 'approval_withdrawn', 'results_waiting', 'result_unsealed', 'write_overlap', 'coordination_profile_required', 'instructions_unreadable'
        -- codegen:WorkerRoundNextRefused:end
    )),
    -- Structured facts explaining next_refused (JSON object, or '' when none).
    next_refused_detail TEXT NOT NULL DEFAULT '' CHECK (next_refused_detail = '' OR json_valid(next_refused_detail)),
    PRIMARY KEY (worker_id, ordinal),
    CHECK (settled_at IS NOT NULL OR (checkpoint_id IS NULL AND legacy_folder_holders IS NULL)),
    CHECK (settled_at IS NULL OR (checkpoint_id IS NULL) != (legacy_folder_holders IS NULL)),
    CHECK ((instruction_first_seq IS NULL) = (instruction_last_seq IS NULL)),
    CHECK (instruction_first_seq IS NULL OR (instruction_first_seq > 0 AND instruction_last_seq >= instruction_first_seq))
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX idx_worker_rounds_one_unsettled ON worker_rounds(worker_id) WHERE settled_at IS NULL;

-- A round's job belongs to the worker's session and child session.
CREATE TRIGGER worker_rounds_job_binding BEFORE INSERT ON worker_rounds
WHEN NEW.start_checkpoint_id IS NOT NULL OR NOT EXISTS (
    SELECT 1 FROM worker_jobs j JOIN workers w ON w.id = NEW.worker_id
    WHERE j.id = NEW.job_id AND j.parent_session_id = w.session_id
      AND (j.child_session_id IS NULL OR w.child_session_id IS NULL OR j.child_session_id = w.child_session_id)
)
BEGIN SELECT RAISE(ABORT, 'round job belongs to another worker'); END;
CREATE TRIGGER worker_rounds_start_binding BEFORE UPDATE OF start_checkpoint_id ON worker_rounds
WHEN OLD.start_checkpoint_id IS NOT NULL OR NEW.settled_at IS NOT NULL OR NOT EXISTS (
    SELECT 1 FROM worker_jobs j WHERE j.id = OLD.job_id AND COALESCE(j.workspace_relpath, '') = ''
)
BEGIN SELECT RAISE(ABORT, 'a round starts only at folder binding'); END;
CREATE TRIGGER worker_rounds_settled_once BEFORE UPDATE ON worker_rounds
WHEN OLD.settled_at IS NOT NULL OR NEW.worker_id IS NOT OLD.worker_id OR NEW.ordinal IS NOT OLD.ordinal
    OR NEW.job_id IS NOT OLD.job_id OR NEW.operation_id IS NOT OLD.operation_id
    OR (OLD.preparation_generation != 0 AND NEW.preparation_generation != OLD.preparation_generation)
BEGIN SELECT RAISE(ABORT, 'a settled round is immutable'); END;

-- Messages are immutable; a correction is another message. Sender and
-- recipient roles are an open set validated by their consumers.
CREATE TABLE worker_messages (
    id TEXT PRIMARY KEY,
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    sender_role TEXT NOT NULL CHECK (sender_role != '' AND sender_role NOT GLOB '*[^a-z_]*'),
    sender_id TEXT NOT NULL CHECK (sender_id != ''),
    recipient_role TEXT NOT NULL CHECK (recipient_role != '' AND recipient_role NOT GLOB '*[^a-z_]*'),
    -- An instruction directs the worker. A note only informs, in either direction.
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/workerrecords.MessageKind
        'instruction', 'note'
    )),
    round_ordinal INTEGER,
    body TEXT NOT NULL DEFAULT '',
    artifact_ref TEXT NOT NULL DEFAULT '',
    needs_reply INTEGER NOT NULL DEFAULT 0 CHECK (needs_reply IN (0, 1)),
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    created_at TEXT NOT NULL,
    UNIQUE (worker_id, seq),
    CHECK (kind = 'note' OR recipient_role = 'worker'),
    CHECK (body != '' OR artifact_ref != ''),
    FOREIGN KEY (worker_id, round_ordinal) REFERENCES worker_rounds(worker_id, ordinal)
) STRICT;

CREATE INDEX idx_worker_messages_recipient_seq ON worker_messages(worker_id, recipient_role, seq);
CREATE INDEX idx_worker_messages_recipient_created ON worker_messages(worker_id, recipient_role, created_at, seq);

CREATE TRIGGER worker_messages_immutable BEFORE UPDATE ON worker_messages
BEGIN SELECT RAISE(ABORT, 'worker messages are immutable'); END;

-- Multi-target reply links from one message to one or more earlier messages
-- on the same worker.
CREATE TABLE worker_message_replies (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    message_seq INTEGER NOT NULL CHECK (message_seq > 0),
    reply_to_seq INTEGER NOT NULL CHECK (reply_to_seq > 0 AND reply_to_seq < message_seq),
    PRIMARY KEY (worker_id, message_seq, reply_to_seq),
    FOREIGN KEY (worker_id, message_seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE,
    FOREIGN KEY (worker_id, reply_to_seq) REFERENCES worker_messages(worker_id, seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_message_replies_target ON worker_message_replies(worker_id, reply_to_seq);

CREATE TRIGGER worker_message_replies_immutable BEFORE UPDATE ON worker_message_replies
BEGIN SELECT RAISE(ABORT, 'worker message replies are immutable'); END;

-- Reply request lifecycle for messages stored with needs_reply = 1. A request
-- opens waiting and closes once: answered by an opposite-side message naming
-- it in reply_to, or ended when the worker is closed.
CREATE TABLE worker_reply_requests (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    state TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN (
        -- codegen:WorkerReplyState:start
        'waiting', 'answered', 'ended'
        -- codegen:WorkerReplyState:end
    )),
    closed_by TEXT NOT NULL DEFAULT '',
    closed_at TEXT,
    answer_seq INTEGER,
    PRIMARY KEY (worker_id, seq),
    CHECK ((state = 'waiting') = (closed_at IS NULL)),
    CHECK ((state = 'waiting') = (closed_by = '')),
    CHECK ((state = 'answered') = (answer_seq IS NOT NULL)),
    CHECK (answer_seq IS NULL OR answer_seq > seq),
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE,
    FOREIGN KEY (worker_id, answer_seq) REFERENCES worker_messages(worker_id, seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_reply_requests_waiting ON worker_reply_requests(worker_id, seq) WHERE state = 'waiting';

CREATE TRIGGER worker_reply_requests_close_once BEFORE UPDATE ON worker_reply_requests
WHEN OLD.state != 'waiting'
    OR NEW.worker_id IS NOT OLD.worker_id
    OR NEW.seq IS NOT OLD.seq
BEGIN SELECT RAISE(ABORT, 'a closed reply request cannot change'); END;

-- When a message's complete body reached its recipient's model in an answered
-- request. Written once: the first read stands and repeats are no-ops.
CREATE TABLE worker_message_reads (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    reader_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    read_at TEXT NOT NULL CHECK (read_at != ''),
    source TEXT NOT NULL CHECK (source IN (
        -- values:internal/workerrecords.ReadSource
        'presented', 'query'
    )),
    ref TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (worker_id, seq, reader_session_id),
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_message_reads_reader ON worker_message_reads(reader_session_id, worker_id, seq);

CREATE TRIGGER worker_message_reads_immutable BEFORE UPDATE ON worker_message_reads
BEGIN SELECT RAISE(ABORT, 'worker message reads are immutable'); END;

-- The exact instructions a round opens with, by message identity.
CREATE TABLE worker_round_openings (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    round INTEGER NOT NULL CHECK (round > 0),
    seq INTEGER NOT NULL CHECK (seq > 0),
    PRIMARY KEY (worker_id, round, seq),
    FOREIGN KEY (worker_id, round) REFERENCES worker_rounds(worker_id, ordinal) ON DELETE CASCADE,
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_round_openings_message ON worker_round_openings(worker_id, seq, round);

-- A message that could not be shown whole to its recipient session.
CREATE TABLE worker_message_blocks (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    reader_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    reason TEXT NOT NULL CHECK (reason IN (
        -- values:internal/workerrecords.BlockReason
        'screened'
    )),
    at TEXT NOT NULL CHECK (at != ''),
    PRIMARY KEY (worker_id, seq, reader_session_id),
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_message_blocks_reader ON worker_message_blocks(reader_session_id, worker_id, seq);

-- Every stop asked for a job that had not ended. A second stop is another row;
-- one that repeats keeps its id and its first row.
CREATE TABLE worker_stops (
    worker_job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    id TEXT NOT NULL CHECK (id != ''),
    requested_by TEXT NOT NULL CHECK (requested_by IN (
        -- values:internal/workerrecords.StopRequester
        'coordinator', 'person', 'host'
    )),
    reason TEXT NOT NULL DEFAULT '',
    -- The worker's last message when the stop was asked for. What comes after it
    -- was sent in knowledge of the stop.
    message_seq INTEGER NOT NULL CHECK (message_seq >= 0),
    requested_at TEXT NOT NULL CHECK (requested_at != ''),
    PRIMARY KEY (worker_job_id, id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER worker_stops_immutable BEFORE UPDATE ON worker_stops
BEGIN SELECT RAISE(ABORT, 'a recorded stop is immutable'); END;

-- How each result was handled. Accounting and the fate of its changes are
-- separate: accounting lands nothing, and shelved changes may still land or
-- be rejected. Landed and rejected are final.
CREATE TABLE worker_result_dispositions (
    result_id TEXT PRIMARY KEY REFERENCES worker_results(id) ON DELETE CASCADE,
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    accounted_operation_id TEXT NOT NULL DEFAULT '',
    accounted_at TEXT,
    change_state TEXT NOT NULL DEFAULT '' CHECK (change_state IN (
        -- codegen:ChangeState:start
        '', 'landed', 'rejected', 'shelved'
        -- codegen:ChangeState:end
    )),
    change_operation_id TEXT NOT NULL DEFAULT '',
    landed_change_id TEXT REFERENCES landed_changes(id) ON DELETE SET NULL,
    shelve_reason TEXT NOT NULL DEFAULT '',
    changed_at TEXT,
    criteria_outcomes_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(criteria_outcomes_json)),
    CHECK ((accounted_at IS NULL) = (accounted_operation_id = '')),
    CHECK ((change_state = '') = (changed_at IS NULL)),
    CHECK ((change_state = '') = (change_operation_id = '')),
    CHECK ((change_state = 'shelved') = (shelve_reason != '')),
    CHECK (change_state = 'landed' OR landed_change_id IS NULL)
) STRICT;

CREATE INDEX idx_worker_result_dispositions_worker ON worker_result_dispositions(worker_id);
CREATE INDEX idx_worker_result_dispositions_landed ON worker_result_dispositions(landed_change_id);

CREATE TRIGGER worker_result_dispositions_binding BEFORE INSERT ON worker_result_dispositions
WHEN NOT EXISTS (
    SELECT 1 FROM worker_results r JOIN worker_rounds w ON w.job_id = r.worker_job_id
    WHERE r.id = NEW.result_id AND w.worker_id = NEW.worker_id
)
BEGIN SELECT RAISE(ABORT, 'result belongs to another worker'); END;
CREATE TRIGGER worker_result_dispositions_final BEFORE UPDATE ON worker_result_dispositions
WHEN NEW.result_id IS NOT OLD.result_id OR NEW.worker_id IS NOT OLD.worker_id
    OR (OLD.accounted_at IS NOT NULL AND (NEW.accounted_at IS NOT OLD.accounted_at OR NEW.accounted_operation_id IS NOT OLD.accounted_operation_id))
    OR (OLD.change_state IN (
        -- codegen:ChangeState.settled:start
        'landed', 'rejected'
        -- codegen:ChangeState.settled:end
    ) AND (NEW.change_state IS NOT OLD.change_state OR NEW.change_operation_id IS NOT OLD.change_operation_id))
    OR (OLD.change_state != '' AND NEW.change_state = '')
    OR (OLD.criteria_outcomes_json != '[]' AND NEW.criteria_outcomes_json IS NOT OLD.criteria_outcomes_json)
BEGIN SELECT RAISE(ABORT, 'a recorded disposition cannot be undone'); END;

-- One row per worker: its latest round job, whether that round is unsettled,
-- whether any settled result still has changes open or shelved, and the change
-- state of the latest settled result that changed anything.
CREATE VIEW IF NOT EXISTS worker_assignment_state AS
SELECT
    w.id AS worker_id,
    CAST(COALESCE((
        SELECT latest.job_id
        FROM worker_rounds latest
        WHERE latest.worker_id = w.id
        ORDER BY latest.ordinal DESC
        LIMIT 1
    ), '') AS TEXT) AS latest_job_id,
    CAST(COALESCE((
        SELECT CASE WHEN latest.settled_at IS NULL THEN 1 ELSE 0 END
        FROM worker_rounds latest
        WHERE latest.worker_id = w.id
        ORDER BY latest.ordinal DESC
        LIMIT 1
    ), 0) AS INTEGER) AS latest_round_unsettled,
    CAST(EXISTS (
        SELECT 1
        FROM worker_rounds r
        JOIN worker_jobs rj ON rj.id = r.job_id
        LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
        LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
        WHERE r.worker_id = w.id
          AND r.settled_at IS NOT NULL
          AND (
              (r.checkpoint_id != '' AND res.id IS NOT NULL AND (
                  COALESCE(d.change_state, '') = 'shelved'
                  OR (COALESCE(d.change_state, '') = '' AND COALESCE(rj.merge_status, '') != 'merged' AND COALESCE(rj.merge_status, '') NOT IN (
                      -- codegen:WorkerMergeStatus.refused:start
                      'orphaned', 'rejected'
                      -- codegen:WorkerMergeStatus.refused:end
                  ))
              ))
              OR (COALESCE(r.checkpoint_id, '') = '' AND json_extract(rj.scope_json, '$.mode') = 'write' AND (
                  (COALESCE(d.change_state, '') = 'shelved' AND COALESCE(rj.merge_status, '') NOT IN ('',
                      -- codegen:WorkerMergeStatus=aborted:start
                      'aborted'
                      -- codegen:WorkerMergeStatus=aborted:end
                  ))
                  OR (COALESCE(d.change_state, '') = '' AND COALESCE(rj.merge_status, '') IN (
                      -- codegen:WorkerMergeStatus.in_flight:start
                      'pending', 'applying', 'rebasing'
                      -- codegen:WorkerMergeStatus.in_flight:end
                  ))
              ))
          )
    ) AS INTEGER) AS has_unlanded_changes,
    CAST(COALESCE((
        SELECT CASE
            WHEN COALESCE(d.change_state, '') = 'landed' THEN 'landed'
            WHEN COALESCE(d.change_state, '') = 'shelved' THEN 'shelved'
            WHEN COALESCE(d.change_state, '') = 'rejected' THEN 'rejected'
            WHEN COALESCE(rj.merge_status, '') = 'merged' THEN 'landed'
            WHEN COALESCE(rj.merge_status, '') IN (
                -- codegen:WorkerMergeStatus.refused:start
                'orphaned', 'rejected'
                -- codegen:WorkerMergeStatus.refused:end
            ) THEN 'rejected'
            ELSE 'open'
        END
        FROM worker_rounds r
        JOIN worker_jobs rj ON rj.id = r.job_id
        LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
        LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
        WHERE r.worker_id = w.id
          AND r.settled_at IS NOT NULL
          AND (
              r.checkpoint_id != ''
              OR (json_extract(rj.scope_json, '$.mode') = 'write' AND COALESCE(rj.merge_status, '') NOT IN ('',
                  -- codegen:WorkerMergeStatus=aborted:start
                  'aborted'
                  -- codegen:WorkerMergeStatus=aborted:end
              ))
          )
        ORDER BY r.ordinal DESC
        LIMIT 1
    ), '') AS TEXT) AS latest_changed_state
FROM workers w;

-- Each workspace preparation for a worker: the promotion and preparation
-- journal stages it followed, the source it selected, and the writable
-- binding generation it produced.
CREATE TABLE worker_workspace_preparations (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL CHECK (generation > 0),
    source_result_id TEXT REFERENCES worker_results(id) ON DELETE SET NULL,
    base_result_id TEXT NOT NULL DEFAULT '',
    preparation_ref TEXT NOT NULL DEFAULT '',
    binding_generation INTEGER NOT NULL CHECK (binding_generation >= 0),
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    created_at TEXT NOT NULL,
    -- The workspace lacks the result the worker was started on, because a rejection took it out.
    start_left_out INTEGER NOT NULL DEFAULT 0 CHECK (start_left_out IN (0, 1)),
    lost_round_job_id TEXT NOT NULL DEFAULT '',
    lost_lane_ref TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (worker_id, generation)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_workspace_preparations_source ON worker_workspace_preparations(source_result_id);

-- Prerequisites name a producer worker, or an exact result to start on. The
-- key holds which: the producer's worker id, or 'base' for the one result.
CREATE TABLE worker_dependencies (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    dependency_key TEXT NOT NULL,
    producer_worker_id TEXT REFERENCES workers(id) ON DELETE CASCADE,
    base_result_id TEXT REFERENCES worker_results(id) ON DELETE CASCADE,
    operation_id TEXT NOT NULL CHECK (operation_id != ''),
    created_at TEXT NOT NULL,
    PRIMARY KEY (worker_id, dependency_key),
    CHECK ((producer_worker_id IS NULL) != (base_result_id IS NULL)),
    CHECK (producer_worker_id IS NULL OR producer_worker_id != worker_id),
    CHECK (dependency_key = COALESCE(producer_worker_id, 'base'))
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_dependencies_producer ON worker_dependencies(producer_worker_id);
CREATE INDEX idx_worker_dependencies_base ON worker_dependencies(base_result_id);

CREATE TRIGGER worker_dependencies_same_session BEFORE INSERT ON worker_dependencies
WHEN NEW.producer_worker_id IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM workers c JOIN workers p ON p.session_id = c.session_id
    WHERE c.id = NEW.worker_id AND p.id = NEW.producer_worker_id
)
BEGIN SELECT RAISE(ABORT, 'prerequisite worker belongs to another session'); END;
CREATE TRIGGER worker_dependencies_immutable BEFORE UPDATE ON worker_dependencies
BEGIN SELECT RAISE(ABORT, 'prerequisites are immutable'); END;

-- Idempotency receipts: replaying an operation returns its receipt, and other
-- content under the same identity is refused.
CREATE TABLE worker_operations (
    operation_id TEXT PRIMARY KEY CHECK (operation_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind != ''),
    request_digest TEXT NOT NULL CHECK (request_digest != ''),
    receipt_json TEXT NOT NULL CHECK (json_valid(receipt_json)),
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX idx_worker_operations_session ON worker_operations(session_id);

CREATE TRIGGER worker_operations_immutable BEFORE UPDATE ON worker_operations
BEGIN SELECT RAISE(ABORT, 'operation receipts are immutable'); END;

-- Durable monotonic worker generation triggers on sessions.worker_generation.
-- All triggers are UPDATE-only so no trigger inserts rows into any table.
CREATE TRIGGER worker_parent_gen_jobs_insert AFTER INSERT ON worker_jobs
WHEN NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != ''
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_jobs_update AFTER UPDATE OF status, merge_status, child_session_id, parent_session_id ON worker_jobs
WHEN OLD.status IS NOT NEW.status
  OR OLD.merge_status IS NOT NEW.merge_status
  OR OLD.child_session_id IS NOT NEW.child_session_id
  OR OLD.parent_session_id IS NOT NEW.parent_session_id
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.parent_session_id
      AND NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != '';
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = OLD.parent_session_id
      AND OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
      AND OLD.parent_session_id IS NOT NEW.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_jobs_delete AFTER DELETE ON worker_jobs
WHEN OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = OLD.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_results_insert AFTER INSERT ON worker_results
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_results_update AFTER UPDATE OF delivered_at ON worker_results
WHEN OLD.delivered_at IS NOT NEW.delivered_at
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_insert AFTER INSERT ON worker_decisions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_update AFTER UPDATE OF id, job_id, decision_json, delivered_at ON worker_decisions
WHEN OLD.id IS NOT NEW.id
  OR OLD.job_id IS NOT NEW.job_id
  OR OLD.decision_json IS NOT NEW.decision_json
  OR OLD.delivered_at IS NOT NEW.delivered_at
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_delete AFTER DELETE ON worker_decisions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = OLD.job_id);
END;

CREATE TRIGGER worker_parent_gen_workers_insert AFTER INSERT ON workers
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.session_id;
END;

CREATE TRIGGER worker_parent_gen_workers_update AFTER UPDATE OF closed_at, child_session_id, results_ahead ON workers
WHEN OLD.closed_at IS NOT NEW.closed_at
  OR OLD.child_session_id IS NOT NEW.child_session_id
  OR OLD.results_ahead IS NOT NEW.results_ahead
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.session_id;
END;

CREATE TRIGGER worker_parent_gen_stops_insert AFTER INSERT ON worker_stops
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_rounds_insert AFTER INSERT ON worker_rounds
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_rounds_update AFTER UPDATE OF settled_at, checkpoint_id, next_round, next_refused, next_refused_detail ON worker_rounds
WHEN OLD.settled_at IS NOT NEW.settled_at
  OR OLD.checkpoint_id IS NOT NEW.checkpoint_id
  OR OLD.next_round IS NOT NEW.next_round
  OR OLD.next_refused IS NOT NEW.next_refused
  OR OLD.next_refused_detail IS NOT NEW.next_refused_detail
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dispositions_insert AFTER INSERT ON worker_result_dispositions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dispositions_update AFTER UPDATE OF accounted_at, change_state ON worker_result_dispositions
WHEN OLD.accounted_at IS NOT NEW.accounted_at OR OLD.change_state IS NOT NEW.change_state
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dependencies_insert AFTER INSERT ON worker_dependencies
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dependencies_delete AFTER DELETE ON worker_dependencies
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = OLD.worker_id);
END;

CREATE TRIGGER worker_parent_gen_prerequisites_insert AFTER INSERT ON worker_prerequisites
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_prerequisites_delete AFTER DELETE ON worker_prerequisites
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = OLD.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_checkpoints_insert AFTER INSERT ON checkpoints
WHEN NEW.status = 'pending'
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = NEW.session_id)
      AND id IS NOT NULL;
END;

CREATE TRIGGER worker_parent_gen_checkpoints_update AFTER UPDATE OF status ON checkpoints
WHEN OLD.status IS NOT NEW.status AND (OLD.status = 'pending' OR NEW.status = 'pending')
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = NEW.session_id)
      AND id IS NOT NULL;
END;

-- Command evidence settlement precedes publication of retained output.
CREATE TABLE invocation_program_publications (
    program_id TEXT PRIMARY KEY REFERENCES invocation_programs(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    state TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN (
        -- codegen:ProgramPublicationState:start
        'preparing', 'staged', 'committed', 'abandoned'
        -- codegen:ProgramPublicationState:end
    )),
    intent_json TEXT NOT NULL DEFAULT '',
    intent_digest TEXT NOT NULL DEFAULT '',
    primary_custody_start INTEGER NOT NULL DEFAULT 0 CHECK (primary_custody_start >= 0),
    chat_session_id TEXT NOT NULL DEFAULT '',
    shared_custody_start INTEGER NOT NULL DEFAULT 0 CHECK (shared_custody_start >= 0),
    materialized INTEGER NOT NULL DEFAULT 0 CHECK (materialized IN (0,1)),
    damaged_error TEXT NOT NULL DEFAULT '',
    CHECK ((chat_session_id = '') = (shared_custody_start = 0)),
    CHECK (state = 'staged' OR (primary_custody_start = 0 AND shared_custody_start = 0)),
    CHECK (materialized = 0 OR state = 'committed'),
    CHECK (damaged_error = '' OR (state = 'committed' AND materialized = 0)),
    CHECK ((state IN (
        -- codegen:ProgramPublicationState.unwritten:start
        'preparing', 'abandoned'
        -- codegen:ProgramPublicationState.unwritten:end
    ) AND intent_json = '' AND intent_digest = '') OR
           (state = 'staged' AND json_valid(intent_json) AND length(CAST(intent_json AS BLOB)) <= 1048576 AND length(intent_digest) = 64) OR
           (state = 'committed' AND intent_json = '' AND length(intent_digest) = 64))
) STRICT;

CREATE INDEX idx_program_publications_pending
    ON invocation_program_publications(program_id)
    WHERE state IN (
        -- codegen:ProgramPublicationState.written:start
        'staged', 'committed'
        -- codegen:ProgramPublicationState.written:end
    ) AND materialized = 0 AND damaged_error = '';

CREATE INDEX idx_program_publications_primary_custody
    ON invocation_program_publications(session_id, primary_custody_start)
    WHERE state = 'staged' AND primary_custody_start > 0;

CREATE INDEX idx_program_publications_shared_custody
    ON invocation_program_publications(chat_session_id, shared_custody_start)
    WHERE state = 'staged' AND shared_custody_start > 0;

CREATE INDEX idx_program_publications_session
    ON invocation_program_publications(session_id);

CREATE TABLE invocation_program_publication_pages (
    program_id TEXT NOT NULL REFERENCES invocation_program_publications(program_id) ON DELETE CASCADE,
    page_index INTEGER NOT NULL CHECK (page_index >= 0),
    page_json TEXT NOT NULL CHECK (json_valid(page_json) AND length(CAST(page_json AS BLOB)) <= 1048576),
    PRIMARY KEY (program_id, page_index)
) WITHOUT ROWID, STRICT;

CREATE TABLE invocation_program_publication_fallbacks (
    write_id TEXT NOT NULL CHECK (write_id <> ''),
    program_id TEXT REFERENCES invocation_program_publications(program_id) ON DELETE CASCADE,
    portion_index INTEGER NOT NULL CHECK (portion_index >= 0),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    chat_session_id TEXT NOT NULL,
    fallback_json TEXT NOT NULL CHECK (json_valid(fallback_json) AND length(CAST(fallback_json AS BLOB)) <= 1048576),
    fallback_digest TEXT NOT NULL CHECK (length(fallback_digest) = 64),
    CHECK (program_id IS NULL OR program_id = write_id),
    PRIMARY KEY (write_id, portion_index)
) WITHOUT ROWID, STRICT;

CREATE INDEX idx_program_publication_fallbacks_session
    ON invocation_program_publication_fallbacks(session_id);

CREATE INDEX idx_program_publication_fallbacks_chat
    ON invocation_program_publication_fallbacks(chat_session_id);
CREATE INDEX idx_program_publication_fallbacks_program
    ON invocation_program_publication_fallbacks(program_id);

CREATE TRIGGER invocation_program_publications_no_abandon_with_fallback
BEFORE UPDATE OF state ON invocation_program_publications
WHEN NEW.state = 'abandoned'
  AND EXISTS (SELECT 1 FROM invocation_program_publication_fallbacks f WHERE f.program_id = NEW.program_id)
BEGIN
    SELECT RAISE(ABORT, 'program publication with fallback cannot be abandoned');
END;

CREATE TABLE watch_registrations (
    watch_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    owner_kind TEXT NOT NULL CHECK (owner_kind IN (
        -- codegen:WatchOwnerKind:start
        'session', 'job', 'person'
        -- codegen:WatchOwnerKind:end
    )),
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    worker_job_id TEXT REFERENCES worker_jobs(id) ON DELETE CASCADE,
    owner_person_id TEXT REFERENCES people(id),
    handle TEXT NOT NULL CHECK (handle != ''),
    seq INTEGER NOT NULL CHECK (seq >= 0),
    derived_command_handle TEXT,
    creating_invocation_id TEXT,
    standing_draft TEXT CHECK (standing_draft IS NULL OR json_valid(standing_draft)),
    conditions_json TEXT NOT NULL CHECK (json_valid(conditions_json)),
    authority_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(authority_json)),
    cursors_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(cursors_json)),
    delivery TEXT NOT NULL CHECK (delivery IN (
        -- values:internal/watch.DeliveryMode
        'collect', 'wake', 'run'
    )),
    repeat INTEGER NOT NULL DEFAULT 0 CHECK (repeat IN (0,1)),
    expires_at TEXT,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:WatchState:start
        'live', 'terminal', 'enabled', 'paused', 'disabled', 'completed'
        -- codegen:WatchState:end
    )),
    state_reason TEXT CHECK (state_reason IS NULL OR state_reason IN (
        -- codegen:WatchStateReason:start
        'person', 'consecutive_failures', 'target_unavailable', 'source_unavailable', 'owner_access_revoked'
        -- codegen:WatchStateReason:end
    )),
    terminal_outcome TEXT CHECK (terminal_outcome IS NULL OR terminal_outcome IN (
        -- values:internal/watch.TerminalOutcome
        'completed', 'expired', 'canceled', 'source_lost', 'kept', 'dismissed'
    )),
    slot_released INTEGER NOT NULL DEFAULT 0 CHECK (slot_released IN (0,1)),
    match_seq INTEGER NOT NULL DEFAULT 0 CHECK (match_seq >= 0),
    overflow_count INTEGER NOT NULL DEFAULT 0 CHECK (overflow_count >= 0),
    overflow_summary_json TEXT CHECK (overflow_summary_json IS NULL OR json_valid(overflow_summary_json)),
    final_receipt_id TEXT,
    final_receipt_json TEXT CHECK (final_receipt_json IS NULL OR json_valid(final_receipt_json)),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    ended_at TEXT,
    CHECK ((owner_kind = 'person') = (session_id IS NULL)),
    CHECK ((owner_kind = 'person') = (owner_person_id IS NOT NULL)),
    CHECK ((owner_kind = 'job') = (worker_job_id IS NOT NULL)),
    CHECK ((owner_kind = 'person') = (state IN (
        -- codegen:WatchState.person_owned:start
        'enabled', 'paused', 'disabled', 'completed'
        -- codegen:WatchState.person_owned:end
    ))),
    CHECK ((owner_kind = 'person') OR (expires_at IS NOT NULL AND expires_at != '')),
    CHECK ((state = 'terminal') = (terminal_outcome IS NOT NULL))
) STRICT;

CREATE INDEX idx_watch_registrations_project_fk ON watch_registrations(project_id);
CREATE INDEX idx_watch_registrations_session_fk ON watch_registrations(session_id);
CREATE INDEX idx_watch_registrations_worker_job_fk ON watch_registrations(worker_job_id);
CREATE INDEX idx_watch_registrations_owner_person_fk ON watch_registrations(owner_person_id);
CREATE UNIQUE INDEX idx_watch_registrations_session_handle
    ON watch_registrations(session_id, handle)
    WHERE session_id IS NOT NULL;
CREATE UNIQUE INDEX idx_watch_registrations_invocation
    ON watch_registrations(session_id, creating_invocation_id)
    WHERE session_id IS NOT NULL AND creating_invocation_id IS NOT NULL AND creating_invocation_id != '';
CREATE UNIQUE INDEX idx_watch_registrations_derived_cmd
    ON watch_registrations(session_id, COALESCE(worker_job_id, ''), derived_command_handle)
    WHERE session_id IS NOT NULL AND derived_command_handle IS NOT NULL AND derived_command_handle != '';

CREATE TABLE standing_watch_settings (
    watch_id TEXT PRIMARY KEY REFERENCES watch_registrations(watch_id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name TEXT NOT NULL CHECK (length(name) >= 1 AND length(name) <= 80),
    name_folded TEXT NOT NULL CHECK (name_folded != ''),
    prompt TEXT NOT NULL CHECK (length(prompt) >= 1 AND length(prompt) <= 8000),
    gate_json TEXT CHECK (gate_json IS NULL OR json_valid(gate_json)),
    gate_baseline_json TEXT CHECK (gate_baseline_json IS NULL OR json_valid(gate_baseline_json)),
    min_gap_minutes INTEGER NOT NULL DEFAULT 15 CHECK (min_gap_minutes >= 15 AND min_gap_minutes <= 1440),
    target_json TEXT NOT NULL CHECK (json_valid(target_json)),
    workflow_id TEXT NOT NULL DEFAULT '',
    model_id TEXT NOT NULL DEFAULT '',
    run_spend_limit_usd REAL NOT NULL DEFAULT 2.00 CHECK (run_spend_limit_usd >= 0.10 AND run_spend_limit_usd <= 100.00),
    allow_unpriced INTEGER NOT NULL DEFAULT 0 CHECK (allow_unpriced IN (0,1)),
    billing_start_ns INTEGER NOT NULL DEFAULT 0,
    billing_reset_ns INTEGER NOT NULL DEFAULT 0,
    daily_run_cap INTEGER NOT NULL DEFAULT 8 CHECK (daily_run_cap >= 1 AND daily_run_cap <= 96),
    time_zone TEXT NOT NULL CHECK (time_zone != ''),
    interval_anchor TEXT NOT NULL,
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    kept_from_session_id TEXT,
    kept_from_handle TEXT,
    last_outcome TEXT,
    last_started_at TEXT,
    UNIQUE (project_id, name_folded)
) STRICT;

CREATE INDEX idx_standing_watch_settings_project_fk ON standing_watch_settings(project_id);

CREATE TABLE watch_project_sequences (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    sequence INTEGER NOT NULL CHECK (sequence > 0)
) STRICT;

CREATE TABLE watch_runs (
    sequence INTEGER NOT NULL DEFAULT 0 CHECK (sequence >= 0),
    watch_name TEXT NOT NULL DEFAULT '',
    run_id TEXT PRIMARY KEY,
    watch_id TEXT NOT NULL,
    billing_start_ns INTEGER,
    created_session_id TEXT,
    checkpoint_id TEXT,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    run_key TEXT NOT NULL UNIQUE CHECK (run_key != ''),
    status TEXT NOT NULL CHECK (status IN (
        -- codegen:WatchRunStatus:start
        'pending', 'queued', 'running', 'waiting_for_owner', 'completed', 'failed', 'fenced', 'canceled', 'skipped_overlap', 'skipped_unchanged', 'skipped_daily_cap', 'skipped_busy', 'missed'
        -- codegen:WatchRunStatus:end
    )),
    config_generation INTEGER NOT NULL DEFAULT 1 CHECK (config_generation > 0),
    execution_json TEXT CHECK (execution_json IS NULL OR json_valid(execution_json)),
    reserved_at TEXT,
    scheduled_for TEXT NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    missed_count INTEGER NOT NULL DEFAULT 0 CHECK (missed_count >= 0),
    condition_detail_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(condition_detail_json)),
    gate_snapshot_json TEXT CHECK (gate_snapshot_json IS NULL OR json_valid(gate_snapshot_json)),
    prompt_snapshot TEXT NOT NULL DEFAULT '',
    spend_limit_usd REAL NOT NULL DEFAULT 2.00,
    allow_unpriced INTEGER NOT NULL DEFAULT 0 CHECK (allow_unpriced IN (0,1)),
    created_at TEXT NOT NULL,
    started_at TEXT,
    ended_at TEXT
) STRICT;

CREATE UNIQUE INDEX idx_watch_runs_active_watch ON watch_runs(watch_id)
    WHERE reserved_at IS NOT NULL OR status IN (
        -- codegen:WatchRunStatus.in_session:start
        'running', 'waiting_for_owner'
        -- codegen:WatchRunStatus.in_session:end
    );
CREATE UNIQUE INDEX idx_watch_runs_active_session ON watch_runs(session_id)
    WHERE session_id IS NOT NULL AND (reserved_at IS NOT NULL OR status IN (
        -- codegen:WatchRunStatus.in_session:start
        'running', 'waiting_for_owner'
        -- codegen:WatchRunStatus.in_session:end
    ));
CREATE INDEX idx_watch_runs_watch_fk ON watch_runs(watch_id, rtrim(scheduled_for,'Z') || '!' || rtrim(created_at,'Z') || '!' || run_id DESC);
CREATE INDEX idx_watch_runs_project_ended ON watch_runs(project_id, rtrim(ended_at,'Z')) WHERE ended_at IS NOT NULL;
CREATE INDEX idx_watch_runs_project_status ON watch_runs(project_id, status, scheduled_for);
CREATE INDEX idx_watch_runs_session_fk ON watch_runs(session_id) WHERE session_id IS NOT NULL;

CREATE TABLE watch_run_workers (
    job_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES watch_runs(run_id) ON DELETE CASCADE
) STRICT;
CREATE INDEX idx_watch_run_workers_run_fk ON watch_run_workers(run_id);

CREATE INDEX idx_watch_runs_day ON watch_runs(watch_id, billing_start_ns);

-- Bind a call once, before provider I/O. Reusing the chat or worker for a
-- later run must not move a delayed receipt to that run. Retention may
-- compact the original receipt before a long-lived checkpoint resumes.
CREATE TABLE watch_run_charges (
    call_id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES watch_runs(run_id) ON DELETE CASCADE,
    estimated_nano_usd INTEGER NOT NULL,
    missing INTEGER NOT NULL CHECK (missing IN (0,1))
) STRICT;
CREATE INDEX idx_watch_run_charges_run_fk ON watch_run_charges(run_id);

CREATE VIEW watch_billable_sessions AS
SELECT s.id AS session_id, r.run_id
FROM sessions s JOIN watch_runs r ON s.root_session_id = r.session_id
WHERE r.status IN (
    -- codegen:WatchRunStatus.in_session:start
    'running', 'waiting_for_owner'
    -- codegen:WatchRunStatus.in_session:end
) AND (
    s.id = r.session_id OR EXISTS (
        SELECT 1 FROM worker_jobs j JOIN watch_run_workers w ON j.id = w.job_id
        WHERE j.child_session_id = s.id AND j.status IN (
            -- codegen:WorkerStatus.started_unsettled:start
            'running', 'waiting'
            -- codegen:WorkerStatus.started_unsettled:end
        ) AND w.run_id = r.run_id
    )
);

CREATE VIEW watch_call_estimates AS
SELECT id, CASE WHEN no_charge = 1 THEN 0 ELSE COALESCE(estimated_nano_usd, 0) END AS amount,
    (no_charge = 0 AND status != 'started' AND
     (status = 'unknown' OR unpriced = 1 OR unpriced_tokens > 0 OR unpriced_cache_tokens > 0
      OR estimated_nano_usd IS NULL OR usage_source = 'provider_partial')) AS missing
FROM llm_calls;

CREATE TRIGGER watch_charge_started AFTER INSERT ON llm_calls
BEGIN
    INSERT INTO watch_run_charges(call_id, run_id, estimated_nano_usd, missing)
    SELECT NEW.id, s.run_id, c.amount, c.missing
    FROM watch_billable_sessions s JOIN watch_call_estimates c ON c.id = NEW.id
    WHERE s.session_id = NEW.session_id
    ON CONFLICT(call_id) DO NOTHING;
END;

CREATE TRIGGER watch_charge_reported AFTER UPDATE ON llm_calls
BEGIN
    UPDATE watch_run_charges SET (estimated_nano_usd, missing) =
        (SELECT amount, missing FROM watch_call_estimates WHERE id = NEW.id)
    WHERE call_id = NEW.id;
END;

CREATE TRIGGER watch_charge_void AFTER DELETE ON llm_calls WHEN OLD.status = 'started'
BEGIN
    DELETE FROM watch_run_charges WHERE call_id = OLD.id;
END;

CREATE TABLE watch_run_invocations (
    session_id TEXT NOT NULL,
    tool_call_id TEXT NOT NULL,
    run_id TEXT NOT NULL REFERENCES watch_runs(run_id) ON DELETE CASCADE,
    PRIMARY KEY (session_id, tool_call_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_watch_run_invocations_run_fk ON watch_run_invocations(run_id);

CREATE TABLE standing_watch_chat_provenance (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    watch_id TEXT NOT NULL,
    watch_name TEXT NOT NULL,
    run_id TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_standing_watch_chat_provenance_project_fk ON standing_watch_chat_provenance(project_id);
CREATE INDEX idx_standing_watch_chat_provenance_watch ON standing_watch_chat_provenance(watch_id);

CREATE TABLE watch_matches (
    match_id TEXT PRIMARY KEY,
    watch_id TEXT NOT NULL REFERENCES watch_registrations(watch_id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq >= 1),
    source_kind TEXT NOT NULL CHECK (source_kind != ''),
    source_occurrence_id TEXT NOT NULL CHECK (source_occurrence_id != ''),
    outcome TEXT NOT NULL CHECK (outcome != ''),
    evidence_json TEXT NOT NULL CHECK (json_valid(evidence_json) AND length(CAST(evidence_json AS BLOB)) <= 2048),
    retained_ref TEXT,
    restricted INTEGER NOT NULL DEFAULT 0 CHECK (restricted IN (0,1)),
    reservation_state TEXT NOT NULL CHECK (reservation_state IN (
        -- codegen:WatchReservationState:start
        'pending', 'reserved', 'delivered', 'canceled'
        -- codegen:WatchReservationState:end
    )),
    delivery_id TEXT,
    created_at TEXT NOT NULL,
    receipt_handle TEXT,
    UNIQUE (watch_id, source_occurrence_id),
    UNIQUE (watch_id, seq)
) STRICT;

CREATE INDEX idx_watch_matches_watch_pending
    ON watch_matches(watch_id, seq)
    WHERE reservation_state = 'pending';
CREATE INDEX idx_watch_matches_delivery
    ON watch_matches(delivery_id)
    WHERE delivery_id IS NOT NULL;

CREATE TABLE watch_deliveries (
    delivery_id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_job_id TEXT REFERENCES worker_jobs(id) ON DELETE CASCADE,
    destination_kind TEXT NOT NULL CHECK (destination_kind IN (
        -- codegen:WatchDestinationKind:start
        'request', 'lease', 'final_receipt', 'ambient_wake'
        -- codegen:WatchDestinationKind:end
    )),
    destination_id TEXT NOT NULL CHECK (destination_id != ''),
    request_attempt_id TEXT CHECK (request_attempt_id IS NULL OR (destination_kind = 'request' AND request_attempt_id != '')),
    request_iteration INTEGER CHECK ((request_iteration IS NULL) = (request_attempt_id IS NULL)),
    match_ids_json TEXT NOT NULL CHECK (json_valid(match_ids_json)),
    watch_ids_json TEXT NOT NULL CHECK (json_valid(watch_ids_json)),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:WatchDeliveryState:start
        'reserved', 'committed', 'released'
        -- codegen:WatchDeliveryState:end
    )),
    created_at TEXT NOT NULL,
    committed_at TEXT,
    UNIQUE (session_id, destination_kind, destination_id)
) STRICT;

CREATE INDEX idx_watch_deliveries_session_fk ON watch_deliveries(session_id);
CREATE INDEX idx_watch_deliveries_worker_job_fk ON watch_deliveries(worker_job_id);

CREATE TABLE watch_wait_selections (
    lease_id TEXT NOT NULL REFERENCES wait_leases(id) ON DELETE CASCADE,
    watch_id TEXT NOT NULL REFERENCES watch_registrations(watch_id) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK (handle != ''),
    expires_at TEXT,
    PRIMARY KEY (lease_id, watch_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_watch_wait_selections_watch_fk ON watch_wait_selections(watch_id);

CREATE TABLE watch_session_state (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
    stop_fence_seq INTEGER NOT NULL DEFAULT 0 CHECK (stop_fence_seq >= 0),
    stopped_at TEXT,
    wake_admissions_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(wake_admissions_json)),
    wake_retry_due_at TEXT,
    queued_wake_batch_id TEXT
) STRICT, WITHOUT ROWID;

-- Home submissions: the reserved project, chat and first prompt of each launch.
CREATE TABLE IF NOT EXISTS home_starts (
    launch_id TEXT PRIMARY KEY,
    person_id TEXT NOT NULL REFERENCES people(id),
    choices_json TEXT NOT NULL,
    choices_digest TEXT NOT NULL,
    project_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    progress TEXT NOT NULL CHECK (progress IN (
        -- codegen:HomeStartProgress:start
        'reserved', 'project_created', 'session_bound'
        -- codegen:HomeStartProgress:end
    )),
    disposition TEXT NOT NULL CHECK (disposition IN (
        -- codegen:HomeStartDisposition:start
        'active', 'stopped', 'retired'
        -- codegen:HomeStartDisposition:end
    )),
    revision INTEGER NOT NULL CHECK (revision > 0),
    failure_code TEXT NOT NULL DEFAULT '',
    failure_resumable INTEGER NOT NULL DEFAULT 0 CHECK (failure_resumable IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    -- A Stop that arrives before its PUT reserves no project or session.
    CHECK ((project_id = '') = (session_id = '')),
    CHECK (project_id != '' OR (disposition = 'stopped' AND choices_digest = ''))
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX IF NOT EXISTS idx_home_starts_project
    ON home_starts(project_id) WHERE project_id != '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_home_starts_session
    ON home_starts(session_id) WHERE session_id != '';

CREATE INDEX IF NOT EXISTS idx_home_starts_unfinished
    ON home_starts(progress, disposition);

CREATE INDEX IF NOT EXISTS idx_home_starts_person
    ON home_starts(person_id);

CREATE TABLE IF NOT EXISTS home_start_operations (
    operation_id TEXT PRIMARY KEY,
    launch_id TEXT NOT NULL REFERENCES home_starts(launch_id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN (
        -- codegen:HomeStartOperationState:start
        'current', 'retired'
        -- codegen:HomeStartOperationState:end
    )),
    replaced_by TEXT NOT NULL DEFAULT '',
    CHECK ((state = 'current') = (replaced_by = ''))
) STRICT, WITHOUT ROWID;

CREATE UNIQUE INDEX IF NOT EXISTS idx_home_start_operations_current
    ON home_start_operations(launch_id) WHERE state = 'current';

CREATE INDEX IF NOT EXISTS idx_home_start_operations_launch
    ON home_start_operations(launch_id);

-- Deleting the created project or chat retires the start, so a late replay
-- cannot recreate either.
CREATE TRIGGER IF NOT EXISTS home_starts_project_deleted
AFTER DELETE ON projects
BEGIN
    UPDATE home_starts
    SET disposition = 'retired', revision = revision + 1
    WHERE project_id = old.id AND disposition != 'retired';
END;

CREATE TRIGGER IF NOT EXISTS home_starts_session_deleted
AFTER DELETE ON sessions
BEGIN
    UPDATE home_starts
    SET disposition = 'retired', revision = revision + 1
    WHERE session_id = old.id AND disposition != 'retired';
END;

CREATE TABLE IF NOT EXISTS command_completions (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK (handle != ''),
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    occurrence_id TEXT NOT NULL CHECK (occurrence_id != ''),
    outcome TEXT NOT NULL CHECK (outcome != ''),
    code TEXT NOT NULL,
    digest TEXT NOT NULL,
    finished_at TEXT NOT NULL,
    published_at TEXT NOT NULL,
    PRIMARY KEY (session_id, handle, attempt)
) STRICT, WITHOUT ROWID;

-- A session's next-turn queue holds: holder '' is the person's explicit pause;
-- a non-empty holder is the client_id of a window arranging the queue.
CREATE TABLE IF NOT EXISTS queue_holds (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    holder TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (session_id, holder)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS coordinator_completion_cues (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    intent_id TEXT NOT NULL DEFAULT '',
    outcome_delivered INTEGER NOT NULL DEFAULT 0 CHECK (outcome_delivered IN (0, 1)),
    final_item_delivered INTEGER NOT NULL DEFAULT 0 CHECK (final_item_delivered IN (0, 1))
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS python_receipts (
    execution_id TEXT PRIMARY KEY CHECK (execution_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    actor TEXT NOT NULL DEFAULT '',
    view TEXT NOT NULL DEFAULT '',
    checkout_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    revision TEXT NOT NULL CHECK (length(revision) = 64),
    started_at TEXT NOT NULL,
    completed_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_python_receipts_session_id ON python_receipts(session_id);

CREATE TABLE IF NOT EXISTS python_settlements (
    execution_id TEXT NOT NULL PRIMARY KEY CHECK (execution_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    -- The tool call that ran the program, or empty.
    tool_call_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN (
        -- values:internal/portablepython.DatabaseOutcome
        'decided', 'published', 'incomplete', 'refused', 'discarded'
    )),
    record_json TEXT NOT NULL CHECK (json_valid(record_json))
) STRICT;

CREATE TABLE IF NOT EXISTS python_settlement_steps (
    id INTEGER PRIMARY KEY,
    execution_id TEXT NOT NULL REFERENCES python_settlements(execution_id) ON DELETE CASCADE,
    position INTEGER NOT NULL CHECK (position >= 0),
    change_json TEXT NOT NULL CHECK (json_valid(change_json)),
    content BLOB,
    operations_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(operations_json)),
    expected_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(expected_json)),
    published_json TEXT CHECK (published_json IS NULL OR json_valid(published_json)),
    failure_json TEXT CHECK (failure_json IS NULL OR json_valid(failure_json)),
    finished INTEGER NOT NULL DEFAULT 0 CHECK (finished IN (0, 1)),
    CHECK (finished = 0 OR (content IS NULL AND (published_json IS NOT NULL OR failure_json IS NOT NULL))),
    UNIQUE (execution_id, position)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_python_settlements_call ON python_settlements(session_id, tool_call_id);
CREATE INDEX IF NOT EXISTS idx_python_settlements_decided ON python_settlements(outcome) WHERE outcome = 'decided';

CREATE TABLE IF NOT EXISTS process_runs (
    handle TEXT NOT NULL CHECK (handle != ''),
    attempt INTEGER NOT NULL CHECK (attempt >= 1),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    incarnation TEXT NOT NULL CHECK (incarnation != ''),
    mode TEXT NOT NULL CHECK (mode IN (
        -- values:internal/bgprocess.JobMode
        'awaited', 'background'
    )),
    -- 1 once the call that started the run can return before its end.
    backgrounded INTEGER NOT NULL DEFAULT 0 CHECK (backgrounded IN (0, 1)),
    command TEXT NOT NULL,
    started_at TEXT NOT NULL,
    ended_at TEXT,
    outcome TEXT CHECK (outcome IN (
        -- values:internal/processruns.Outcome
        'succeeded', 'failed', 'canceled', 'lost'
    )),
    sub_state TEXT CHECK (sub_state IN (
        -- values:internal/processruns.SubState
        'exited', 'stopped', 'unavailable', 'lost'
    )),
    reason TEXT CHECK (reason != ''),
    failure TEXT CHECK (failure != ''),
    exit_code INTEGER,
    signal TEXT CHECK (signal != ''),
    refusals INTEGER CHECK (refusals >= 0),
    PRIMARY KEY (handle, attempt),
    CHECK ((outcome IS NULL) = (sub_state IS NULL)),
    CHECK (outcome IS NOT NULL OR (reason IS NULL AND failure IS NULL AND exit_code IS NULL AND signal IS NULL)),
    -- Nobody saw a lost run end.
    CHECK ((ended_at IS NOT NULL) = (outcome IS NOT NULL AND outcome != 'lost')),
    CHECK (refusals IS NULL OR ended_at IS NOT NULL)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_process_runs_session ON process_runs(session_id, started_at);
CREATE INDEX IF NOT EXISTS idx_process_runs_open ON process_runs(incarnation) WHERE outcome IS NULL;

-- A run whose pause holds its workers has no pending job: whatever makes a job
-- ready meanwhile leaves it held for the pause.
CREATE TRIGGER worker_jobs_held_by_pause_insert AFTER INSERT ON worker_jobs
WHEN NEW.status = 'pending' AND EXISTS (SELECT 1 FROM workflow_runs WHERE id = NEW.workflow_run_id AND holds_workers = 1)
BEGIN UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = NEW.id; END;
CREATE TRIGGER worker_jobs_held_by_pause_update AFTER UPDATE OF status ON worker_jobs
WHEN NEW.status = 'pending' AND EXISTS (SELECT 1 FROM workflow_runs WHERE id = NEW.workflow_run_id AND holds_workers = 1)
BEGIN UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = NEW.id; END;
-- Only a paused run holds its workers. Whatever ends the pause, the run going on
-- or ending, lets them go in the same write.
CREATE TRIGGER workflow_runs_release_workers AFTER UPDATE OF status, holds_workers ON workflow_runs
WHEN NEW.holds_workers = 1 AND NEW.status != 'paused'
BEGIN
    UPDATE workflow_runs SET holds_workers = 0 WHERE id = NEW.id;
    UPDATE worker_jobs SET status = 'pending', hold_reason = ''
    WHERE workflow_run_id = NEW.id AND hold_reason = 'pause' AND cancel_requested_at IS NULL;
END;

CREATE VIEW worker_round_changes AS
SELECT facts.*,
       COALESCE(facts.changed, facts.awaiting_decision, 0) AS file_result
FROM (
    SELECT r.*, res.id AS result_id, d.change_state, l.undone_at, d.accounted_at, d.shelve_reason,
           CASE
               WHEN r.settled_at IS NULL OR j.id IS NULL OR res.id IS NULL THEN NULL
               WHEN r.checkpoint_id IS NOT NULL THEN
                   r.checkpoint_id != ''
               WHEN l.worker_job_id = j.id AND (
                   json_array_length(NULLIF(l.changed_paths_json, '')) > 0 OR
                   json_array_length(NULLIF(l.deleted_paths_json, '')) > 0
               ) THEN 1
           END AS changed,
           (r.settled_at IS NOT NULL AND j.id IS NOT NULL AND res.id IS NOT NULL AND (
               d.change_state != '' OR j.merge_status IN (
                   -- codegen:WorkerMergeStatus.in_flight:start
                   'pending', 'applying', 'rebasing'
                   -- codegen:WorkerMergeStatus.in_flight:end
               )
           )) AS awaiting_decision
    FROM worker_rounds r
    LEFT JOIN worker_jobs j ON j.id = r.job_id
    LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
    LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
    LEFT JOIN landed_changes l ON l.id = d.landed_change_id
) facts;

-- One file a person chose to leave out of the edit review settings.
CREATE TABLE content_review_skips (
    id TEXT PRIMARY KEY CHECK (id != ''),
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- NULL for a file outside every attached folder; its path is absolute.
    root_id TEXT REFERENCES project_roots(id) ON DELETE CASCADE,
    path TEXT NOT NULL CHECK (path != ''),
    -- NULL has no end.
    ends_at TEXT
) STRICT, WITHOUT ROWID;
CREATE UNIQUE INDEX idx_content_review_skips_file ON content_review_skips(project_id, COALESCE(root_id, ''), path);
CREATE INDEX idx_content_review_skips_root ON content_review_skips(root_id);

-- Unified durable event store across all sessions. Internal global_seq is the
-- single stable private occurrence identity used by delivery; it never leaves
-- the host. An event lives as long as a session that may read it.
CREATE TABLE IF NOT EXISTS event_log_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    epoch TEXT NOT NULL CHECK (epoch != '')
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS event_log (
    global_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    epoch TEXT NOT NULL CHECK (epoch != ''),
    session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    payload_json TEXT,
    kind TEXT NOT NULL CHECK (kind != ''),
    task_id TEXT,
    requirement_id TEXT,
    round INTEGER NOT NULL DEFAULT 0 CHECK (round >= 0),
    source_record_id TEXT NOT NULL DEFAULT '',
    task_outcome TEXT,
    requirement_state TEXT,
    created_at TEXT NOT NULL,
    CHECK ((session_id IS NULL) = (payload_json IS NULL))
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_event_log_idempotency
    ON event_log(epoch, kind, COALESCE(task_id, ''), round, source_record_id)
    WHERE session_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_event_log_session
    ON event_log(session_id, kind, source_record_id) WHERE session_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_event_log_epoch_kind
    ON event_log(epoch, kind, global_seq);
CREATE INDEX IF NOT EXISTS idx_event_log_task
    ON event_log(task_id) WHERE task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_event_log_requirement
    ON event_log(requirement_id) WHERE requirement_id IS NOT NULL;

-- Authoritative session audience recorded once per event at AppendEventTx.
CREATE TABLE IF NOT EXISTS event_log_audience (
    global_seq INTEGER NOT NULL REFERENCES event_log(global_seq) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    PRIMARY KEY (global_seq, session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_event_log_audience_session
    ON event_log_audience(session_id, global_seq);
CREATE TRIGGER IF NOT EXISTS event_log_ends_with_its_audience AFTER DELETE ON event_log_audience
WHEN NOT EXISTS (SELECT 1 FROM event_log_audience WHERE global_seq = OLD.global_seq)
BEGIN
    DELETE FROM event_log WHERE global_seq = OLD.global_seq;
END;

-- Distinct opaque visible_epoch per (session_id, ledger_epoch, basis_key),
-- where basis_key is derived dynamically from the catalog's permission kinds.
CREATE TABLE IF NOT EXISTS event_log_visibility_epochs (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ledger_epoch TEXT NOT NULL CHECK (ledger_epoch != ''),
    basis_key TEXT NOT NULL CHECK (basis_key != ''),
    visible_epoch TEXT NOT NULL UNIQUE CHECK (visible_epoch != ''),
    next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
    PRIMARY KEY (session_id, ledger_epoch, basis_key)
) STRICT, WITHOUT ROWID;

-- Gap-free visible sequence per opaque visible_epoch.
CREATE TABLE IF NOT EXISTS event_log_visible_seq (
    visible_epoch TEXT NOT NULL REFERENCES event_log_visibility_epochs(visible_epoch) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    global_seq INTEGER NOT NULL REFERENCES event_log(global_seq) ON DELETE CASCADE,
    PRIMARY KEY (visible_epoch, seq),
    UNIQUE (visible_epoch, global_seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_event_log_visible_seq_global
    ON event_log_visible_seq(global_seq);

-- Durable private global high-water marks captured once at actual task start
-- and actual task settlement inside the owning transactions.
CREATE TABLE IF NOT EXISTS task_event_watermarks (
    task_id TEXT NOT NULL CHECK (task_id != ''),
    task_kind TEXT NOT NULL CHECK (task_kind != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    ledger_epoch TEXT NOT NULL CHECK (ledger_epoch != ''),
    started_global_seq INTEGER NOT NULL CHECK (started_global_seq >= 0),
    settled_global_seq INTEGER CHECK (settled_global_seq IS NULL OR settled_global_seq >= started_global_seq),
    PRIMARY KEY (task_id, session_id, ledger_epoch)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_task_event_watermarks_session
    ON task_event_watermarks(session_id);

-- Per-visible-epoch captured high-water bounds, so started_seq and settled_seq
-- stay what they were within a visibility basis.
CREATE TABLE IF NOT EXISTS task_visible_watermarks (
    task_id TEXT NOT NULL CHECK (task_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    visible_epoch TEXT NOT NULL REFERENCES event_log_visibility_epochs(visible_epoch) ON DELETE CASCADE,
    started_seq INTEGER NOT NULL CHECK (started_seq >= 0),
    settled_seq INTEGER CHECK (settled_seq IS NULL OR settled_seq >= started_seq),
    PRIMARY KEY (task_id, session_id, visible_epoch)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_task_visible_watermarks_session
    ON task_visible_watermarks(session_id);
CREATE INDEX IF NOT EXISTS idx_task_visible_watermarks_epoch
    ON task_visible_watermarks(visible_epoch);

-- Immutable decision requests and lifecycle transitions.
CREATE TABLE IF NOT EXISTS worker_decision_log (
    decision_id TEXT NOT NULL CHECK (decision_id != ''),
    transition TEXT NOT NULL CHECK (transition IN (
        -- codegen:DecisionTransition:start
        'opened', 'answered', 'cleared'
        -- codegen:DecisionTransition:end
    )),
    parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    child_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    question TEXT NOT NULL DEFAULT '',
    options_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(options_json)),
    blocker_class TEXT NOT NULL DEFAULT '',
    artifact_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(artifact_ids_json)),
    retry_of TEXT,
    created_at TEXT NOT NULL,
    PRIMARY KEY (decision_id, transition)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_worker_decision_log_parent
    ON worker_decision_log(parent_session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_worker_decision_log_child
    ON worker_decision_log(child_session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_worker_decision_log_job
    ON worker_decision_log(job_id, created_at);

CREATE TABLE IF NOT EXISTS watch_table_revisions (
    table_name TEXT PRIMARY KEY CHECK (table_name != ''),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS watch_wake_work (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    store TEXT NOT NULL CHECK (store != ''),
    table_name TEXT NOT NULL CHECK (table_name != ''),
    project_id TEXT NOT NULL DEFAULT '',
    folder TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL CHECK (revision >= 1),
    created_at TEXT NOT NULL
) STRICT;

CREATE INDEX IF NOT EXISTS idx_watch_wake_work_store_table ON watch_wake_work(store, table_name, id);

CREATE TABLE IF NOT EXISTS watch_query_subscriptions (
    saved_objects_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(saved_objects_json)),
    watch_id TEXT PRIMARY KEY CHECK (watch_id != ''),
    handle TEXT NOT NULL CHECK (handle != ''),
    invocation_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL CHECK (project_id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    owner_id TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '',
    root_id TEXT NOT NULL DEFAULT '',
    baseline_id TEXT NOT NULL DEFAULT '',
    included_results_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(included_results_json)),
    sql_text TEXT NOT NULL CHECK (sql_text != ''),
    database_operand TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK (mode IN (
        -- values:internal/sqlshape.Mode
        'satisfied', 'change', 'occurrence'
    )),
    params_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(params_json)),
    attached_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(attached_json)),
    on_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(on_json)),
    keys_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(keys_json)),
    since TEXT NOT NULL DEFAULT '',
    repeat INTEGER NOT NULL DEFAULT 0 CHECK (repeat IN (0, 1)),
    delivery_mode TEXT NOT NULL DEFAULT 'wake' CHECK (delivery_mode IN (
        -- values:internal/watch/queryengine.DeliveryMode
        'collect', 'wake', 'wait'
    )),
    expires_at TEXT NOT NULL DEFAULT '',
    standing INTEGER NOT NULL DEFAULT 0 CHECK (standing IN (0, 1)),
    state TEXT NOT NULL CHECK (state IN (
        -- values:internal/watch/queryengine.SubscriptionState
        'reconciling', 'waiting_for_completeness', 'armed', 'terminal'
    )),
    paused INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0, 1)),
    -- Set when a turn was held back because the session has too much unread.
    held INTEGER NOT NULL DEFAULT 0 CHECK (held IN (0, 1)),
    terminal_reason TEXT NOT NULL DEFAULT '',
    position_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(position_json)),
    complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1)),
    armed INTEGER NOT NULL DEFAULT 1 CHECK (armed IN (0, 1)),
    multiset_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(multiset_json)),
    keyed_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(keyed_json)),
    result_digest TEXT NOT NULL DEFAULT '',
    occurrence_epoch TEXT NOT NULL DEFAULT '',
    examined_through INTEGER NOT NULL DEFAULT 0 CHECK (examined_through >= 0),
    delivered_through INTEGER NOT NULL DEFAULT 0 CHECK (delivered_through >= 0),
    pending_occ_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(pending_occ_json)),
    consecutive_sql_failures INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_sql_failures >= 0),
    anchor_time TEXT NOT NULL,
    last_eval_id INTEGER NOT NULL DEFAULT 0 CHECK (last_eval_id >= 0),
    last_boot_id TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_watch_query_subscriptions_project ON watch_query_subscriptions(project_id, state);
CREATE INDEX IF NOT EXISTS idx_watch_query_subscriptions_session ON watch_query_subscriptions(session_id);

CREATE TABLE IF NOT EXISTS watch_query_retained_bodies (
    handle TEXT PRIMARY KEY CHECK (handle != ''),
    watch_id TEXT NOT NULL REFERENCES watch_query_subscriptions(watch_id) ON DELETE CASCADE,
    body_json TEXT NOT NULL CHECK (json_valid(body_json)),
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_watch_query_retained_bodies_watch ON watch_query_retained_bodies(watch_id);

CREATE TABLE IF NOT EXISTS watch_query_deliveries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    presentation_id TEXT NOT NULL UNIQUE CHECK (presentation_id != ''),
    watch_id TEXT NOT NULL REFERENCES watch_query_subscriptions(watch_id) ON DELETE CASCADE,
    handle TEXT NOT NULL CHECK (handle != ''),
    session_id TEXT NOT NULL DEFAULT '',
    owner_id TEXT NOT NULL DEFAULT '',
    visibility_fingerprint TEXT NOT NULL DEFAULT '',
    envelope_json TEXT NOT NULL CHECK (json_valid(envelope_json)),
    row_bytes INTEGER NOT NULL DEFAULT 0 CHECK (row_bytes >= 0),
    created_at TEXT NOT NULL,
    -- Null until the engine offered it to its reader.
    offered_at TEXT,
    -- The job whose output holds it. The message that tells the job's end shows it.
    job_handle TEXT NOT NULL DEFAULT '',
    -- Set with the message that shows it, in the same transaction.
    shown_at TEXT,
    shown_ref TEXT,
    CHECK ((shown_at IS NULL) = (shown_ref IS NULL)),
    CHECK (shown_at IS NULL OR offered_at IS NOT NULL)
) STRICT;

CREATE INDEX IF NOT EXISTS idx_watch_query_deliveries_open ON watch_query_deliveries(handle, id) WHERE shown_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_watch_query_deliveries_unread ON watch_query_deliveries(session_id) WHERE shown_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_watch_query_deliveries_watch ON watch_query_deliveries(watch_id);
CREATE INDEX IF NOT EXISTS idx_watch_query_deliveries_shown_ref ON watch_query_deliveries(session_id, shown_ref) WHERE shown_ref IS NOT NULL;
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

-- One scan that a session asked for. The row is stored before the scan starts,
-- so that a start which the app did not finish is finished when it opens again.
CREATE TABLE IF NOT EXISTS scan_requests (
    id TEXT PRIMARY KEY CHECK (id != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    categories_json TEXT NOT NULL CHECK (json_valid(categories_json)),
    -- Null for a request that named no paths.
    paths_json TEXT CHECK (paths_json IS NULL OR json_valid(paths_json)),
    -- The folders, files and scanners that were approved.
    start_json TEXT NOT NULL CHECK (json_valid(start_json)),
    state TEXT NOT NULL DEFAULT 'requested' CHECK (state IN (
        -- codegen:ScanRequestState.stored:start
        'requested', 'started', 'failed'
        -- codegen:ScanRequestState.stored:end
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

CREATE INDEX IF NOT EXISTS idx_scan_requests_session ON scan_requests(session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_scan_requests_unstarted ON scan_requests(id) WHERE state = 'requested';

-- One finished result a session has not been shown. The row opens with the
-- fact and closes with the message that shows it; the result itself stays in
-- its own record.
CREATE TABLE owed_results (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/owedresults.Kind
        'worker_result', 'worker_question', 'scan', 'process', 'watch_fire'
    )),
    source_id TEXT NOT NULL CHECK (source_id != ''),
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    opened_at TEXT NOT NULL,
    -- 0 for a command's end and for a row an upgrade or a rewind left owed: only
    -- a turn that starts for another reason shows it.
    starts_turn INTEGER NOT NULL DEFAULT 1 CHECK (starts_turn IN (0, 1)),
    -- 1 for a worker's result that came while the session's checklist had an open
    -- step: the checklist waits for the session to account for it.
    checklist_waits INTEGER NOT NULL DEFAULT 0 CHECK (checklist_waits = 0 OR (checklist_waits = 1 AND kind = 'worker_result')),
    closed_at TEXT,
    -- The message or response that showed the result; null when its source is gone.
    closed_ref TEXT CHECK (closed_ref != ''),
    PRIMARY KEY (session_id, kind, source_id, attempt),
    CHECK (closed_ref IS NULL OR closed_at IS NOT NULL)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_owed_results_open ON owed_results(session_id, opened_at) WHERE closed_at IS NULL;
CREATE INDEX idx_owed_results_closed_ref ON owed_results(session_id, closed_ref) WHERE closed_ref IS NOT NULL;

-- The unread fires in the output of a job that runs or whose end the session is
-- still owed. Once neither holds, no message will show them with the job.
CREATE VIEW IF NOT EXISTS watch_fires_with_job AS
SELECT fire.presentation_id
FROM watch_query_deliveries fire
WHERE fire.job_handle != '' AND fire.shown_at IS NULL AND (
    EXISTS (SELECT 1 FROM process_runs run WHERE run.handle = fire.job_handle AND run.outcome IS NULL)
    OR EXISTS (SELECT 1 FROM owed_results owed WHERE owed.session_id = fire.session_id AND owed.kind = 'process' AND owed.source_id = fire.job_handle AND owed.closed_at IS NULL)
);

-- The fires of --deliver wake subscriptions that a session was not told of. Its
-- workers read theirs with wait.
CREATE VIEW IF NOT EXISTS watch_fires_owed_turn AS
SELECT fire.session_id, fire.presentation_id
FROM watch_query_deliveries fire
JOIN owed_results owed
  ON owed.session_id = fire.session_id AND owed.kind = 'watch_fire' AND owed.source_id = fire.presentation_id
WHERE fire.owner_id = fire.session_id AND owed.starts_turn = 1 AND owed.closed_at IS NULL AND fire.offered_at IS NOT NULL AND fire.shown_at IS NULL
  AND fire.presentation_id NOT IN (SELECT presentation_id FROM watch_fires_with_job);
-- The accepted report of each worker job. source_revision and source_root_digest
-- name the workspace content when the job delivered; both are empty until read.
CREATE TABLE IF NOT EXISTS worker_deliveries (
    job_id TEXT PRIMARY KEY REFERENCES worker_jobs(id) ON DELETE CASCADE,
    report_json TEXT NOT NULL CHECK (json_valid(report_json)),
    tool_call_id TEXT NOT NULL,
    source_revision TEXT NOT NULL DEFAULT '',
    source_root_digest TEXT NOT NULL DEFAULT '',
    accepted_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;
-- What a coordinator asked to do with a worker's changes and what became of it.
-- A row is requested when its command ends and settled by the act itself.
CREATE TABLE IF NOT EXISTS result_decisions (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    relation TEXT NOT NULL CHECK (relation IN (
        -- values:internal/session/resultdecisions.Relation
        'landings', 'rejections', 'shelvings'
    )),
    result_id TEXT NOT NULL,
    request_json TEXT NOT NULL CHECK (json_valid(request_json)),
    tool_call_id TEXT NOT NULL,
    outcome TEXT NOT NULL CHECK (outcome IN (
        -- values:internal/session/resultdecisions.Outcome
        'requested', 'landed', 'rejected', 'shelved', 'conflicts', 'refused', 'interrupted'
    )),
    code TEXT NOT NULL DEFAULT '',
    conflicting_paths_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(conflicting_paths_json)),
    report_json TEXT NOT NULL DEFAULT '' CHECK (report_json = '' OR json_valid(report_json)),
    requested_at TEXT NOT NULL,
    settled_at TEXT,
    CHECK ((outcome = 'requested') = (settled_at IS NULL))
) STRICT;
CREATE INDEX IF NOT EXISTS idx_result_decisions_session ON result_decisions(session_id, relation, requested_at);

-- Files outside the store that a record let go. Only a name written here may be
-- cleaned up: a store that merely lacks a record may be new, or older than the
-- files. The row leaves once the files are gone.
CREATE TABLE released_files (
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/db.ReleasedKind
        'session', 'scan', 'worker_folder'
    )),
    -- The id the files are kept under, or the path of a worker folder.
    name TEXT NOT NULL CHECK (name != ''),
    PRIMARY KEY (kind, name)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER released_files_sessions AFTER DELETE ON sessions
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('session', OLD.id);
END;
CREATE TRIGGER released_files_scans AFTER DELETE ON code_scans
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('scan', OLD.id);
END;
-- Before a job has a folder, its id names one that is being prepared.
CREATE TRIGGER released_files_worker_jobs AFTER DELETE ON worker_jobs
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name)
    VALUES ('worker_folder', COALESCE(NULLIF(OLD.workspace_relpath, ''), OLD.id));
END;
CREATE TRIGGER released_files_worker_job_folders AFTER UPDATE OF workspace_relpath ON worker_jobs
WHEN COALESCE(OLD.workspace_relpath, '') != '' AND NEW.workspace_relpath IS NOT OLD.workspace_relpath
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.workspace_relpath);
END;
CREATE TRIGGER released_files_worker_lanes AFTER DELETE ON worker_workspace_preparations
WHEN OLD.preparation_ref != ''
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.preparation_ref);
END;
CREATE TRIGGER released_files_worker_lane_folders AFTER UPDATE OF preparation_ref ON worker_workspace_preparations
WHEN OLD.preparation_ref != '' AND NEW.preparation_ref != OLD.preparation_ref
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.preparation_ref);
END;
