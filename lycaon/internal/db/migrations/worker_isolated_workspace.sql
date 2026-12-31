ALTER TABLE worker_jobs ADD COLUMN isolated_workspace INTEGER NOT NULL DEFAULT 0 CHECK (isolated_workspace IN (0, 1));
