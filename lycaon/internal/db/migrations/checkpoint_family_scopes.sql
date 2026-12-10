DROP VIEW IF EXISTS pending_checkpoint_scopes;
CREATE VIEW IF NOT EXISTS pending_checkpoint_scopes AS
WITH RECURSIVE scopes(checkpoint_id, session_id, project_id, created_at) AS (
    SELECT c.id AS checkpoint_id, c.session_id AS session_id, c.project_id AS project_id, c.created_at AS created_at
    FROM checkpoints c
    WHERE c.status = 'pending'
    UNION
    SELECT sc.checkpoint_id AS checkpoint_id, parent.id AS session_id, parent.project_id AS project_id, sc.created_at AS created_at
    FROM scopes sc
    JOIN sessions child ON child.id = sc.session_id AND child.project_id = sc.project_id
    JOIN sessions parent ON parent.project_id = sc.project_id AND (
        parent.id = child.parent_session_id
        OR EXISTS (
            SELECT 1 FROM worker_jobs w
            WHERE w.child_session_id = child.id
              AND w.parent_session_id = parent.id
              AND w.project_id = sc.project_id
        )
    )
)
SELECT checkpoint_id, session_id, created_at FROM scopes;
