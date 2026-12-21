SELECT COUNT(*) FROM watch_matches WHERE watch_id = ? AND reservation_state IN (
  -- codegen:WatchReservationState.outstanding:start
  'pending', 'reserved'
  -- codegen:WatchReservationState.outstanding:end
)
