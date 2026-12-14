SELECT wr.watch_id, wr.project_id, sws.name, wr.revision
		 FROM watch_registrations wr JOIN standing_watch_settings sws ON sws.watch_id = wr.watch_id
		 WHERE wr.owner_kind = 'person' AND wr.state IN (
		   -- codegen:WatchState.open:start
		   'enabled', 'paused'
		   -- codegen:WatchState.open:end
		 )
		   AND json_extract(sws.target_json, '$.kind') = 'existing_chat'
		   AND json_extract(sws.target_json, '$.session_id') = ?
