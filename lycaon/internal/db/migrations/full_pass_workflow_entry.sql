CREATE TABLE full_pass_workflow_bindings_new (
    pass_id TEXT NOT NULL REFERENCES security_full_passes(id) ON DELETE CASCADE,
    workflow_run_id TEXT NOT NULL REFERENCES workflow_runs(id) ON DELETE CASCADE,
    workflow_entry_id INTEGER NOT NULL DEFAULT 0 CHECK (workflow_entry_id >= 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (pass_id, workflow_run_id, workflow_entry_id)
) STRICT, WITHOUT ROWID;

INSERT INTO full_pass_workflow_bindings_new (pass_id, workflow_run_id, workflow_entry_id, created_at)
SELECT pass_id, workflow_run_id, 0, created_at FROM full_pass_workflow_bindings;

DROP TABLE full_pass_workflow_bindings;

ALTER TABLE full_pass_workflow_bindings_new RENAME TO full_pass_workflow_bindings;

CREATE INDEX IF NOT EXISTS idx_full_pass_workflow_bindings_run
    ON full_pass_workflow_bindings(workflow_run_id, workflow_entry_id, pass_id);
