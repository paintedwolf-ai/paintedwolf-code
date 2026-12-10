SELECT run_id, watch_id, project_id, run_key, status,
		scheduled_for, COALESCE(session_id, ''), missed_count, condition_detail_json,
		COALESCE(gate_snapshot_json, ''), prompt_snapshot, spend_limit_usd, allow_unpriced,
		created_at, COALESCE(started_at, ''), COALESCE(ended_at, '')
		FROM watch_runs
		WHERE project_id = ?
		  AND (status IN (
		    -- codegen:WatchRunStatus.unsettled:start
		    'pending', 'queued', 'running', 'waiting_for_owner'
		    -- codegen:WatchRunStatus.unsettled:end
		  )
		       OR (ended_at IS NOT NULL AND ended_at != '' AND ended_at >= ?))
		ORDER BY scheduled_for DESC, created_at DESC, run_id DESC
