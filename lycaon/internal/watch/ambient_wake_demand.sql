SELECT (SELECT COUNT(*) FROM watch_fires_owed_turn WHERE session_id = ?1) + (SELECT COUNT(*) FROM watch_registrations wr
		JOIN watch_matches wm ON wm.watch_id = wr.watch_id
		WHERE wr.session_id = ?1 AND wr.owner_kind = 'session' AND wr.delivery = 'wake'
		  AND wm.reservation_state IN (
		    -- codegen:WatchReservationState.outstanding:start
		    'pending', 'reserved'
		    -- codegen:WatchReservationState.outstanding:end
		  ))
