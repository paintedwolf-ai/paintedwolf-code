CREATE TABLE IF NOT EXISTS full_pass_workflow_entry_bindings (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    workflow_entry_id INTEGER NOT NULL CHECK (workflow_entry_id > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, workflow_run_id, workflow_entry_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_full_pass_workflow_entry_bindings_entry
    ON full_pass_workflow_entry_bindings(workflow_run_id, workflow_entry_id, pass_id);
