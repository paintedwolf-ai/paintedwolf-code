
		FROM watch_registrations
		WHERE project_id = ? AND owner_kind IN (
		  -- codegen:WatchOwnerKind.agent:start
		  'session', 'job'
		  -- codegen:WatchOwnerKind.agent:end
		)
		ORDER BY created_at ASC, seq ASC, watch_id ASC
