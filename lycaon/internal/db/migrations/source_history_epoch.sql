ALTER TABLE projects ADD COLUMN source_history_epoch TEXT NOT NULL DEFAULT '';
ALTER TABLE source_effects ADD COLUMN epoch TEXT NOT NULL DEFAULT '';
ALTER TABLE source_effects ADD COLUMN change_class TEXT NOT NULL DEFAULT '';
DROP INDEX IF EXISTS idx_source_effects_project_ordinal;
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_effects_project_ordinal ON source_effects(project_id, epoch, ordinal);
