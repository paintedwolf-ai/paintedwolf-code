CREATE TABLE invocation_program_objectives (
    program_id TEXT PRIMARY KEY REFERENCES invocation_programs(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    root_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL,
    objective_id TEXT NOT NULL,
    check_id INTEGER NOT NULL CHECK (check_id > 0),
    tool_call_id TEXT NOT NULL,
    tool_name TEXT NOT NULL CHECK (tool_name IN ('command','verify')),
    run_disposition TEXT NOT NULL CHECK (run_disposition IN ('exact','related')),
    artifact_kind TEXT NOT NULL,
    artifact_identity TEXT NOT NULL,
    artifact_version TEXT NOT NULL,
    predicate_kind TEXT NOT NULL,
    predicate_checker TEXT NOT NULL DEFAULT '',
    predicate_selector TEXT NOT NULL DEFAULT '',
    predicate_expected TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    declared_at TEXT NOT NULL,
    admitted_at TEXT NOT NULL
) STRICT;

CREATE INDEX idx_invocation_program_objectives_session
    ON invocation_program_objectives(session_id, objective_id);

CREATE INDEX idx_invocation_program_objectives_root
    ON invocation_program_objectives(root_session_id, objective_id);

CREATE TABLE verification_settlements (
    program_id TEXT NOT NULL,
    terminal_occurrence_id TEXT NOT NULL,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    root_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    turn_id TEXT NOT NULL DEFAULT '',
    objective_id TEXT NOT NULL DEFAULT '',
    check_id INTEGER NOT NULL CHECK (check_id > 0),
    tool_call_id TEXT NOT NULL DEFAULT '',
    child_receipt_id TEXT NOT NULL DEFAULT '',
    run_disposition TEXT NOT NULL CHECK (run_disposition IN ('exact','related','configured_project_check','observation')),
    execution_state TEXT NOT NULL CHECK (execution_state IN ('unstarted','running','executed','unknown')),
    observed_verdict TEXT NOT NULL DEFAULT '' CHECK (observed_verdict IN ('','passed','failed','unverifiable','skipped')),
    objective_decision TEXT NOT NULL DEFAULT '' CHECK (objective_decision IN ('','verified','failed','unverified','skipped')),
    exit_code INTEGER,
    assertion_satisfied INTEGER CHECK (assertion_satisfied IS NULL OR assertion_satisfied IN (0,1)),
    source_revision TEXT NOT NULL DEFAULT '',
    source_root_digest TEXT NOT NULL DEFAULT '',
    subject TEXT NOT NULL DEFAULT '',
    detail_ref TEXT NOT NULL DEFAULT '',
    refusal_code TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    settled_at TEXT NOT NULL,
    PRIMARY KEY (program_id, terminal_occurrence_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_verification_settlements_session
    ON verification_settlements(session_id, settled_at);

CREATE INDEX idx_verification_settlements_root
    ON verification_settlements(root_session_id, settled_at);

CREATE INDEX idx_verification_settlements_objective
    ON verification_settlements(root_session_id, objective_id, settled_at);
