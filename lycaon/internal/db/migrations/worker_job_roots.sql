ALTER TABLE worker_jobs ADD COLUMN workspace_roots_json TEXT NOT NULL DEFAULT '' CHECK (workspace_roots_json = '' OR json_valid(workspace_roots_json));
