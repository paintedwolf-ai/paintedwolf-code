SELECT owed.session_id,COALESCE(ss.wake_retry_due_at,'') FROM (
 SELECT session_id FROM watch_fires_owed_turn
 UNION SELECT r.session_id FROM watch_matches m JOIN watch_registrations r ON m.watch_id=r.watch_id
 WHERE r.owner_kind='session' AND r.delivery='wake' AND m.reservation_state IN (
   -- codegen:WatchReservationState.outstanding:start
   'pending', 'reserved'
   -- codegen:WatchReservationState.outstanding:end
 )
) owed LEFT JOIN watch_session_state ss ON ss.session_id=owed.session_id
 WHERE ss.stopped_at IS NULL
