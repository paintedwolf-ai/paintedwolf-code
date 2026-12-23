UPDATE watch_runs SET config_generation=?,execution_json=CASE WHEN execution_json IS NULL THEN NULL ELSE json_set(execution_json,'$.revision',?) END WHERE watch_id=? AND config_generation=? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
) AND run_key LIKE 'manual:%'
