-- Unified durable event store across all sessions. Internal global order never
-- leaves the host; per-session gapless sequences live in event_log_session_seq.
CREATE TABLE IF NOT EXISTS event_log_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    epoch TEXT NOT NULL CHECK (epoch != ''),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Permanent record of every minted epoch so ResetEpochTx never reuses an old
-- epoch (preventing A -> B -> A collisions that would revive old cursors/dedup).
CREATE TABLE IF NOT EXISTS event_log_epochs (
    epoch TEXT PRIMARY KEY CHECK (epoch != ''),
    created_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS event_log (
    global_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    epoch TEXT NOT NULL CHECK (epoch != ''),
    kind TEXT NOT NULL CHECK (kind != ''),
    task_id TEXT,
    requirement_id TEXT,
    round INTEGER NOT NULL DEFAULT 0 CHECK (round >= 0),
    source_record_id TEXT NOT NULL DEFAULT '',
    task_outcome TEXT,
    requirement_state TEXT,
    reason TEXT,
    payload_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(payload_json)),
    is_verification INTEGER NOT NULL DEFAULT 0 CHECK (is_verification IN (0, 1)),
    audit_referenced INTEGER NOT NULL DEFAULT 0 CHECK (audit_referenced IN (0, 1)),
    created_at TEXT NOT NULL
) STRICT;

CREATE UNIQUE INDEX IF NOT EXISTS idx_event_log_idempotency
    ON event_log(epoch, kind, COALESCE(task_id, ''), round, source_record_id);
CREATE INDEX IF NOT EXISTS idx_event_log_epoch_kind
    ON event_log(epoch, kind, global_seq);
CREATE INDEX IF NOT EXISTS idx_event_log_task
    ON event_log(task_id) WHERE task_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_event_log_requirement
    ON event_log(requirement_id) WHERE requirement_id IS NOT NULL;

-- Per-session, per-epoch, per-permission-scope gap-free sequence cursors so
-- withholding a permission kind never creates hidden gaps or leaks watermarks.
CREATE TABLE IF NOT EXISTS event_log_session_cursors (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    epoch TEXT NOT NULL CHECK (epoch != ''),
    perm_scope TEXT NOT NULL CHECK (perm_scope IN ('session', 'coordination', 'coordination,session')),
    next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
    PRIMARY KEY (session_id, epoch, perm_scope)
) STRICT, WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS event_log_session_seq (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    epoch TEXT NOT NULL CHECK (epoch != ''),
    perm_scope TEXT NOT NULL CHECK (perm_scope IN ('session', 'coordination', 'coordination,session')),
    seq INTEGER NOT NULL CHECK (seq > 0),
    global_seq INTEGER NOT NULL REFERENCES event_log(global_seq) ON DELETE CASCADE,
    PRIMARY KEY (session_id, epoch, perm_scope, seq),
    UNIQUE (session_id, perm_scope, global_seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_event_log_session_seq_global
    ON event_log_session_seq(global_seq);

-- Durable idempotency record surviving settled-row pruning so a repeated
-- producer callback after eviction never re-inserts or widens visibility.
CREATE TABLE IF NOT EXISTS event_log_seen (
    epoch TEXT NOT NULL CHECK (epoch != ''),
    kind TEXT NOT NULL CHECK (kind != ''),
    task_id_key TEXT NOT NULL DEFAULT '',
    round INTEGER NOT NULL DEFAULT 0 CHECK (round >= 0),
    source_record_id TEXT NOT NULL CHECK (source_record_id != ''),
    global_seq INTEGER NOT NULL CHECK (global_seq > 0),
    PRIMARY KEY (epoch, kind, task_id_key, round, source_record_id)
) STRICT, WITHOUT ROWID;

-- Durable reader high-water marks captured at actual task start and settlement
-- inside the owning transactions, surviving event retention pruning.
CREATE TABLE IF NOT EXISTS task_event_watermarks (
    task_id TEXT NOT NULL CHECK (task_id != ''),
    task_kind TEXT NOT NULL CHECK (task_kind != ''),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    epoch TEXT NOT NULL CHECK (epoch != ''),
    perm_scope TEXT NOT NULL CHECK (perm_scope IN ('session', 'coordination', 'coordination,session')),
    started_seq INTEGER NOT NULL CHECK (started_seq >= 0),
    settled_seq INTEGER CHECK (settled_seq IS NULL OR settled_seq >= started_seq),
    PRIMARY KEY (task_id, session_id, epoch, perm_scope)
) STRICT, WITHOUT ROWID;

-- Immutable decision requests and lifecycle transitions (opened, answered, cleared).
CREATE TABLE IF NOT EXISTS worker_decision_log (
    decision_id TEXT NOT NULL CHECK (decision_id != ''),
    transition TEXT NOT NULL CHECK (transition IN ('opened', 'answered', 'cleared')),
    parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    child_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    question TEXT NOT NULL DEFAULT '',
    options_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(options_json)),
    blocker_class TEXT NOT NULL DEFAULT '',
    artifact_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(artifact_ids_json)),
    retry_of TEXT,
    answer_json TEXT NOT NULL DEFAULT '' CHECK (answer_json = '' OR json_valid(answer_json)),
    created_at TEXT NOT NULL,
    PRIMARY KEY (decision_id, transition)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_worker_decision_log_parent
    ON worker_decision_log(parent_session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_worker_decision_log_child
    ON worker_decision_log(child_session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_worker_decision_log_job
    ON worker_decision_log(job_id, created_at);

-- Transactional presentation arbiter records. Internal only: no relation reads
-- these tables, and presentation never mutates delivery or accounting facts.
CREATE TABLE IF NOT EXISTS presentation_arbitrations (
    arbitration_id TEXT PRIMARY KEY CHECK (arbitration_id != ''),
    occurrence_key TEXT NOT NULL CHECK (occurrence_key != ''),
    destination_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('observed', 'matched', 'reserved', 'presented')),
    claimant_kind TEXT NOT NULL CHECK (claimant_kind IN ('ambient_pending', 'ambient', 'host_plan')),
    claimant_id TEXT NOT NULL DEFAULT '',
    receipt_id TEXT NOT NULL DEFAULT '',
    suppressed_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (occurrence_key, destination_session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_presentation_arbitrations_dest_state
    ON presentation_arbitrations(destination_session_id, state);

CREATE TABLE IF NOT EXISTS presentation_reference_matches (
    match_id TEXT PRIMARY KEY CHECK (match_id != ''),
    occurrence_key TEXT NOT NULL CHECK (occurrence_key != ''),
    destination_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    watch_id TEXT NOT NULL CHECK (watch_id != ''),
    presentation_id TEXT NOT NULL DEFAULT '',
    projected_rows_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(projected_rows_json)),
    causal_ancestry_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(causal_ancestry_json)),
    created_at TEXT NOT NULL,
    UNIQUE (occurrence_key, destination_session_id, watch_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_presentation_reference_matches_dest
    ON presentation_reference_matches(destination_session_id, occurrence_key);
