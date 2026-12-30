ALTER TABLE session_progress ADD COLUMN next_check_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_check_seq >= 1);
