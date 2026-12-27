ALTER TABLE security_full_passes ADD COLUMN required_roots_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(required_roots_json));
ALTER TABLE security_full_passes ADD COLUMN start_order INTEGER NOT NULL DEFAULT 0;
ALTER TABLE scan_series ADD COLUMN owes_from_order INTEGER NOT NULL DEFAULT 1;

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
