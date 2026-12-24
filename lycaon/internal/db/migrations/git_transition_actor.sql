ALTER TABLE source_git_transitions ADD COLUMN origin TEXT NOT NULL DEFAULT 'external' CHECK (origin IN ('agent', 'user', 'external'));
ALTER TABLE source_git_transitions ADD COLUMN person_id TEXT REFERENCES people(id) CHECK ((origin = 'user') = (person_id IS NOT NULL));
CREATE INDEX idx_source_git_transitions_person
    ON source_git_transitions(person_id) WHERE person_id IS NOT NULL;
UPDATE source_git_transitions SET origin = 'agent' WHERE session_id != '' AND command_window_id IS NULL;
