ALTER TABLE editor_documents ADD COLUMN entry_identity TEXT NOT NULL DEFAULT '';
ALTER TABLE editor_mutations ADD COLUMN batch_id TEXT NOT NULL DEFAULT '';
