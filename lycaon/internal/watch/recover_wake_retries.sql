SELECT ss.session_id,COALESCE(ss.wake_retry_due_at,'') FROM watch_session_state ss
 WHERE ss.stopped_at IS NULL AND (EXISTS(SELECT 1 FROM watch_fires_owed_turn fire WHERE fire.session_id=ss.session_id)
 OR EXISTS(SELECT 1 FROM watch_matches m JOIN watch_registrations r ON m.watch_id=r.watch_id
 WHERE r.owner_kind='session' AND r.session_id=ss.session_id AND r.delivery='wake' AND m.reservation_state IN (
   -- codegen:WatchReservationState.outstanding:start
   'pending', 'reserved'
   -- codegen:WatchReservationState.outstanding:end
 )))
