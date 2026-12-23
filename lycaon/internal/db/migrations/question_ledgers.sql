-- Unified durable event store across all sessions. Internal global_seq is the
-- single stable private occurrence identity used by reservations, retention,
-- and delivery; it never leaves the host.
CREATE TABLE IF NOT EXISTS event_log_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    epoch TEXT NOT NULL CHECK (epoch != ''),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Permanent record of every minted ledger and visibility epoch so no epoch ID
-- is ever reused (preventing A -> B -> A collisions).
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

-- Authoritative session audience recorded once per event at AppendEventTx.
CREATE TABLE IF NOT EXISTS event_log_audience (
    global_seq INTEGER NOT NULL REFERENCES event_log(global_seq) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    PRIMARY KEY (global_seq, session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_event_log_audience_session
    ON event_log_audience(session_id, global_seq);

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

-- Per-visible-epoch captured high-water bounds so pruning never alters
-- started_seq or settled_seq within a visibility basis.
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
    claimant_id TEXT NOT NULL CHECK (claimant_id != ''),
    claim_generation INTEGER NOT NULL DEFAULT 1 CHECK (claim_generation > 0),
    receipt_id TEXT NOT NULL DEFAULT '',
    suppressed_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (occurrence_key, destination_session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_presentation_arbitrations_dest_state
    ON presentation_arbitrations(destination_session_id, state);

-- Presented rows are kept; redelivery reads only the outstanding ones.
CREATE INDEX IF NOT EXISTS idx_presentation_arbitrations_reserved
    ON presentation_arbitrations(created_at, arbitration_id) WHERE state = 'reserved';

CREATE TABLE IF NOT EXISTS presentation_admissions (
    occurrence_key         TEXT NOT NULL CHECK (occurrence_key != ''),
    destination_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    claimant_kind          TEXT NOT NULL CHECK (claimant_kind IN ('ambient_pending', 'ambient', 'host_plan')),
    claimant_id            TEXT NOT NULL CHECK (claimant_id != ''),
    receipt_id             TEXT NOT NULL CHECK (receipt_id != ''),
    admitted_at            TEXT NOT NULL,
    PRIMARY KEY (occurrence_key, destination_session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_presentation_admissions_destination
    ON presentation_admissions(destination_session_id);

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
