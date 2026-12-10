
		FROM watch_registrations
		WHERE session_id = ? AND owner_kind IN (
		  -- codegen:WatchOwnerKind.agent:start
		  'session', 'job'
		  -- codegen:WatchOwnerKind.agent:end
		)
		ORDER BY seq ASC
