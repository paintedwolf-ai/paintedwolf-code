ALTER TABLE session_entries_rebuild RENAME TO session_entries;

CREATE INDEX IF NOT EXISTS idx_model_outputs_session_message
    ON model_outputs(session_id, message_id);
