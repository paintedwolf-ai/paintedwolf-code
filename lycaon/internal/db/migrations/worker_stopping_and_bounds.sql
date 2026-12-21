ALTER TABLE workers ADD COLUMN results_ahead INTEGER NOT NULL DEFAULT 8 CHECK (results_ahead >= 0);
ALTER TABLE workers ADD COLUMN stop_requested_at TEXT;
