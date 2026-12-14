SELECT delivery_id, COALESCE(session_id, ''), COALESCE(worker_job_id, ''), payload_json
		 FROM watch_deliveries
		 WHERE session_id = ? AND state = 'committed' AND destination_kind IN (
		   -- codegen:WatchDestinationKind.conversation:start
		   'request', 'ambient_wake'
		   -- codegen:WatchDestinationKind.conversation:end
		 )
		 ORDER BY committed_at DESC
		 LIMIT ?
