DELETE FROM workflow_start_operations WHERE rowid IN (
  SELECT rowid FROM workflow_start_operations WHERE committed_at < ?
    AND workflow_run_id IN (SELECT id FROM workflow_runs
                  WHERE status IN (
                    -- codegen:WorkflowRunStatus.purgeable:start
                    'complete', 'canceled', 'interrupted'
                    -- codegen:WorkflowRunStatus.purgeable:end
                  ))
  ORDER BY rowid LIMIT ?
)
