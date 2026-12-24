SELECT COALESCE(ss.wake_retry_due_at,'')
 FROM watch_session_state ss WHERE ss.session_id=? AND ss.stopped_at IS NULL
 AND (EXISTS(SELECT 1 FROM watch_fires_owed_turn fire WHERE fire.session_id=ss.session_id)
 OR EXISTS(SELECT 1 FROM watch_matches m JOIN watch_registrations r ON r.watch_id=m.watch_id
 WHERE r.session_id=ss.session_id AND r.owner_kind='session' AND r.delivery='wake'
 AND m.reservation_state IN (
   -- codegen:WatchReservationState.outstanding:start
   'pending', 'reserved'
   -- codegen:WatchReservationState.outstanding:end
 )))
