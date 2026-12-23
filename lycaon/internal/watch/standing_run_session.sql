SELECT COUNT(*) FROM (
			SELECT session_id FROM standing_watch_chat_provenance WHERE watch_id = ? AND session_id = ?
			UNION ALL
			SELECT st.id FROM sessions st JOIN standing_watch_chat_provenance p ON p.session_id = st.parent_session_id WHERE p.watch_id = ? AND st.id = ?
			UNION ALL
			SELECT r.session_id FROM watch_runs r WHERE r.watch_id = ? AND r.session_id = ? AND r.status IN (
			  -- codegen:WatchRunStatus.in_session:start
			  'running', 'waiting_for_owner'
			  -- codegen:WatchRunStatus.in_session:end
			)
		)
