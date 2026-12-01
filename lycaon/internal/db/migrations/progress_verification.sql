ALTER TABLE session_progress_items ADD COLUMN verification_json TEXT NOT NULL DEFAULT '' CHECK (verification_json = '' OR json_valid(verification_json));
