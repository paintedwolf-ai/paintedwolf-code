DELETE FROM workflow_commands WHERE (run_id, source_revision) IN (
  SELECT run_id, source_revision FROM workflow_commands WHERE committed_at < ?
    AND run_id IN (SELECT id FROM workflow_runs
         WHERE status IN (
           -- codegen:WorkflowRunStatus.purgeable:start
           'complete', 'canceled', 'interrupted'
           -- codegen:WorkflowRunStatus.purgeable:end
         ))
  ORDER BY committed_at, run_id, source_revision LIMIT ?
)
