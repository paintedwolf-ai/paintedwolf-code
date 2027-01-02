ALTER TABLE scan_run_facts ADD COLUMN worker_source_json TEXT NOT NULL DEFAULT '' CHECK (worker_source_json = '' OR json_type(worker_source_json) = 'object');
