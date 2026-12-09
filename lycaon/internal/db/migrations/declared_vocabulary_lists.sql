DROP VIEW IF EXISTS history_busy_projects;
CREATE VIEW IF NOT EXISTS history_busy_projects AS
 SELECT project_id FROM sessions WHERE status IN ('preparing', 'busy')
 UNION SELECT project_id FROM prompt_submissions WHERE status IN ('queued','running')
 UNION SELECT project_id FROM source_mutations WHERE status IN ('prepared','file_applied','diverged')
 UNION SELECT project_id FROM editor_mutations WHERE status IN ('prepared','file_applied','conflict')
 UNION SELECT project_id FROM editor_documents WHERE dirty=1 OR diverged=1 OR held_agent_version_id!=''
 UNION SELECT project_id FROM worker_jobs WHERE status NOT IN ('complete', 'failed', 'canceled') OR merge_status IN ('pending', 'applying', 'rebasing')
 UNION SELECT project_id FROM workflow_runs WHERE status IN ('running', 'paused', 'paused_on_child')
 UNION SELECT s.project_id FROM pending_checkpoint_scopes p JOIN sessions s ON s.id = p.session_id
 UNION SELECT s.project_id FROM rewind_operations r JOIN sessions s ON s.id = r.session_id WHERE r.status IN ('prepared','applying','files_applied','diverged');
DROP TRIGGER IF EXISTS messages_fts_insert;
CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.visibility IN ('transcript')
      AND (new.kind != 'draft' OR new.draft_status IN ('committed'));
END;
DROP TRIGGER IF EXISTS messages_fts_delete;
CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.visibility IN ('transcript')
      AND (old.kind != 'draft' OR old.draft_status IN ('committed'));
END;
DROP TRIGGER IF EXISTS messages_fts_update;
CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.visibility IN ('transcript')
      AND (old.kind != 'draft' OR old.draft_status IN ('committed'));
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.visibility IN ('transcript')
      AND (new.kind != 'draft' OR new.draft_status IN ('committed'));
END;
DROP INDEX IF EXISTS idx_messages_user_turn;
CREATE INDEX idx_messages_user_turn ON messages(session_id, ord, id)
    WHERE role IN ('user') AND visibility NOT IN ('internal') AND kind NOT IN ('workflow_boundary', 'user_continuation') AND COALESCE(workflow_boundary_json, '') = '' AND compaction_checkpoint = 0;
DROP TRIGGER IF EXISTS allocate_session_source_turn;
CREATE TRIGGER allocate_session_source_turn AFTER INSERT ON messages
WHEN NEW.role IN ('user') AND NEW.visibility NOT IN ('internal') AND NEW.kind NOT IN ('workflow_boundary', 'user_continuation') AND COALESCE(NEW.workflow_boundary_json, '') = '' AND NEW.compaction_checkpoint = 0
BEGIN
    INSERT INTO session_source_turns(session_id, opening_message_id, turn)
    SELECT NEW.session_id, NEW.id, COALESCE(MAX(turn), 0) + 1
    FROM session_source_turns WHERE session_id = NEW.session_id;
END;
