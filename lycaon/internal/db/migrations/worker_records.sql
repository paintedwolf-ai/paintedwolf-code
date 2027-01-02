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
    scope_mode TEXT NOT NULL CHECK (scope_mode IN ('read', 'write')),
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
    execution_target TEXT NOT NULL CHECK (execution_target IN ('local', 'runner')),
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

-- When a message's complete body reached its recipient's model in an answered
-- request. Written once: the first read stands and repeats are no-ops.
CREATE TABLE worker_message_reads (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    reader_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    read_at TEXT NOT NULL CHECK (read_at != ''),
    source TEXT NOT NULL CHECK (source IN ('presented', 'query')),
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
    reason TEXT NOT NULL CHECK (reason IN ('screened')),
    at TEXT NOT NULL CHECK (at != ''),
    PRIMARY KEY (worker_id, seq, reader_session_id),
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_message_blocks_reader ON worker_message_blocks(reader_session_id, worker_id, seq);

-- How each result was handled. Accounting and the fate of its changes are
-- separate: accounting lands nothing, and shelved changes may still land or
-- be rejected. Landed and rejected are final.
CREATE TABLE worker_result_dispositions (
    result_id TEXT PRIMARY KEY REFERENCES worker_results(id) ON DELETE CASCADE,
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    accounted_operation_id TEXT NOT NULL DEFAULT '',
    accounted_at TEXT,
    change_state TEXT NOT NULL DEFAULT '' CHECK (change_state IN ('', 'landed', 'rejected', 'shelved')),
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
    OR (OLD.change_state IN ('landed', 'rejected') AND (NEW.change_state IS NOT OLD.change_state OR NEW.change_operation_id IS NOT OLD.change_operation_id))
    OR (OLD.change_state != '' AND NEW.change_state = '')
    OR (OLD.criteria_outcomes_json != '[]' AND NEW.criteria_outcomes_json IS NOT OLD.criteria_outcomes_json)
BEGIN SELECT RAISE(ABORT, 'a recorded disposition cannot be undone'); END;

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

-- Group legacy folder holders during the backfill.
CREATE INDEX worker_upgrade_folders ON worker_jobs(workspace_relpath);
