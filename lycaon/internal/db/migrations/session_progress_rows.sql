ALTER TABLE session_progress ADD COLUMN document_version INTEGER NOT NULL DEFAULT 1 CHECK (document_version >= 1);
