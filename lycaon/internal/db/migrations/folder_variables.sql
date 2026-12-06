ALTER TABLE project_roots ADD COLUMN variable TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_project_roots_variable ON project_roots(project_id, variable) WHERE kind != 'outside' AND variable != '';
