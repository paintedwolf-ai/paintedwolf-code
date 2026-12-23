UPDATE watch_registrations
SET slot_released = CASE WHEN state = 'terminal' AND NOT EXISTS(SELECT 1 FROM watch_matches WHERE watch_id=watch_registrations.watch_id AND reservation_state IN (
  -- codegen:WatchReservationState.outstanding:start
  'pending', 'reserved'
  -- codegen:WatchReservationState.outstanding:end
)) THEN 1 ELSE slot_released END
WHERE watch_id = ?
