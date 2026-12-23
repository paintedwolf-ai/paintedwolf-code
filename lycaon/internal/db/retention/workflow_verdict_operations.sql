DELETE FROM workflow_verdict_operations WHERE rowid IN (
  SELECT rowid FROM workflow_verdict_operations
  WHERE status IN (
    -- codegen:WorkflowVerdictOperationStatus.purgeable:start
    'committed', 'diverged'
    -- codegen:WorkflowVerdictOperationStatus.purgeable:end
  ) AND created_at < ?
    AND run_id IN (SELECT id FROM workflow_runs
         WHERE status IN (
           -- codegen:WorkflowRunStatus.purgeable:start
           'complete', 'canceled', 'interrupted'
           -- codegen:WorkflowRunStatus.purgeable:end
         ))
  ORDER BY rowid LIMIT ?
)
