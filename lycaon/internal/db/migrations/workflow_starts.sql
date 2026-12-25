-- In a released store a person started every open workflow, except the ones that
-- the host attached to a new chat. A child workflow answers through its parent.
UPDATE workflow_runs
SET vars_json = json_set(
    CASE json_type(NULLIF(vars_json, '')) WHEN 'object' THEN vars_json ELSE '{}' END,
    '$.started_by_person', json('true'))
WHERE parent_run_id IS NULL AND attach_policy != 'session_create'
  AND status IN ('running', 'paused', 'paused_on_child');
