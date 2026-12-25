ALTER TABLE evidence_records ADD COLUMN recorded_at TEXT CHECK (recorded_at != '');
