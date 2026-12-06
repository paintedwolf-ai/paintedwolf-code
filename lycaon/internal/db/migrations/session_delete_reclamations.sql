DROP INDEX IF EXISTS idx_source_chat_files_file;
DROP TRIGGER IF EXISTS source_chat_files_chat_insert;

ALTER TABLE source_chat_files RENAME TO source_chat_files_old;

CREATE TABLE source_chat_files (
    session_id TEXT NOT NULL,
    file_id TEXT NOT NULL REFERENCES source_files(id) ON DELETE CASCADE,
    changed INTEGER NOT NULL DEFAULT 0 CHECK (changed IN (0, 1)),
    read INTEGER NOT NULL DEFAULT 0 CHECK (read IN (0, 1)),
    opened INTEGER NOT NULL DEFAULT 0 CHECK (opened IN (0, 1)),
    first_ts TEXT NOT NULL,
    last_ts TEXT NOT NULL,
    CHECK (changed + read + opened > 0),
    PRIMARY KEY (session_id, file_id)
) STRICT, WITHOUT ROWID;

INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
SELECT session_id, file_id, changed, read, opened, first_ts, last_ts
FROM source_chat_files_old;

DROP TABLE source_chat_files_old;

CREATE INDEX IF NOT EXISTS idx_source_chat_files_file ON source_chat_files(file_id);

CREATE TRIGGER IF NOT EXISTS source_chat_files_chat_insert
BEFORE INSERT ON source_chat_files
WHEN NOT EXISTS (
    SELECT 1 FROM sessions s JOIN source_files f ON f.project_id = s.project_id
    WHERE s.id = new.session_id AND f.id = new.file_id AND s.parent_session_id IS NULL
)
BEGIN
    SELECT RAISE(ABORT, 'source_chat_files session_id is not a root chat of the file project');
END;

CREATE TABLE IF NOT EXISTS session_delete_reclamations (
    session_id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE
) STRICT;

CREATE INDEX IF NOT EXISTS idx_session_delete_reclamations_project ON session_delete_reclamations(project_id);
