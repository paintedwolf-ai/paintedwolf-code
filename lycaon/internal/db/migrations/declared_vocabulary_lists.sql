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
