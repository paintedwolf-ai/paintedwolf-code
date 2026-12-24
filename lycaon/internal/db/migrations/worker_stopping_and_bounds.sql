ALTER TABLE workers ADD COLUMN results_ahead INTEGER NOT NULL DEFAULT 8 CHECK (results_ahead >= 0);
ALTER TABLE workers ADD COLUMN stop_requested_at TEXT;
ALTER TABLE workers ADD COLUMN stop_requested_seq INTEGER CHECK (stop_requested_seq IS NULL OR stop_requested_seq >= 0);
ALTER TABLE workers ADD COLUMN stopped_by_coordinator INTEGER NOT NULL DEFAULT 0 CHECK (stopped_by_coordinator IN (0, 1));
ALTER TABLE workers ADD COLUMN stop_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN stop_withdraws INTEGER NOT NULL DEFAULT 0 CHECK (stop_withdraws IN (0, 1));
