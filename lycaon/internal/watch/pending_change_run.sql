SELECT run_id FROM watch_runs WHERE watch_id=? AND status IN (
  -- codegen:WatchRunStatus.not_started:start
  'pending', 'queued'
  -- codegen:WatchRunStatus.not_started:end
) AND reserved_at IS NULL AND run_key LIKE 'change:%' AND config_generation=? AND json_extract(condition_detail_json,'$.alternative')=? LIMIT 1
