UPDATE workflow_runs
SET vars_json = CASE
    WHEN json_type(COALESCE(NULLIF(trim(vars_json), ''), '{}'), '$.child_run') = 'object'
    THEN json_set(
        COALESCE(NULLIF(trim(vars_json), ''), '{}'),
        '$.child_run.id',
        (
            SELECT c.id
            FROM workflow_runs AS c
            WHERE c.parent_run_id = workflow_runs.id
            ORDER BY c.created_at DESC, c.rowid DESC
            LIMIT 1
        )
    )
    ELSE json_set(
        COALESCE(NULLIF(trim(vars_json), ''), '{}'),
        '$.child_run',
        json_object(
            'id',
            (
                SELECT c.id
                FROM workflow_runs AS c
                WHERE c.parent_run_id = workflow_runs.id
                ORDER BY c.created_at DESC, c.rowid DESC
                LIMIT 1
            )
        )
    )
END
WHERE status = 'paused_on_child'
  AND trim(COALESCE(json_extract(NULLIF(trim(vars_json), ''), '$.child_run.id'), '')) = ''
  AND EXISTS (
      SELECT 1
      FROM workflow_runs AS c
      WHERE c.parent_run_id = workflow_runs.id
  );
