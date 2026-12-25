SELECT COALESCE((SELECT wake_retry_due_at FROM watch_session_state WHERE session_id=?1),'')
 WHERE NOT EXISTS(SELECT 1 FROM watch_session_state WHERE session_id=?1 AND stopped_at IS NOT NULL)
 AND (EXISTS(SELECT 1 FROM watch_fires_owed_turn WHERE session_id=?1)
 OR EXISTS(SELECT 1 FROM watch_matches m JOIN watch_registrations r ON r.watch_id=m.watch_id
 WHERE r.session_id=?1 AND r.owner_kind='session' AND r.delivery='wake'
 AND m.reservation_state IN (
   -- codegen:WatchReservationState.outstanding:start
   'pending', 'reserved'
   -- codegen:WatchReservationState.outstanding:end
 )))
