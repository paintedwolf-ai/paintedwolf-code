-- Unified durable event store across all sessions. Internal global_seq is the
-- single stable private occurrence identity used by delivery; it never leaves
-- the host. An event lives as long as a session that may read it.
CREATE TABLE IF NOT EXISTS event_log_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    epoch TEXT NOT NULL CHECK (epoch != ''),
    updated_at TEXT NOT NULL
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

-- A job that has ended waits for no answer and no event.
DELETE FROM worker_decisions WHERE job_id IN (SELECT id FROM worker_jobs WHERE status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
));
UPDATE wait_leases
SET status = 'canceled',
    updated_at = COALESCE((SELECT completed_at FROM worker_jobs WHERE id = worker_job_id), updated_at),
    resolved_at = COALESCE((SELECT completed_at FROM worker_jobs WHERE id = worker_job_id), updated_at)
WHERE status = 'armed' AND worker_job_id IN (SELECT id FROM worker_jobs WHERE status IN (
    -- codegen:WorkerStatus.terminal:start
    'complete', 'failed', 'canceled'
    -- codegen:WorkerStatus.terminal:end
));
