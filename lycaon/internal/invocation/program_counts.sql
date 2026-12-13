SELECT count(*) FILTER (WHERE effect_certainty='completed'),count(*) FILTER (WHERE effect_certainty IN (
  -- codegen:InvocationEffectCertainty.uncertain:start
  'attempted', 'unknown'
  -- codegen:InvocationEffectCertainty.uncertain:end
)),count(*) FILTER (WHERE owner_invoked=1),count(*) FILTER (WHERE owner_invoked=1 AND lifecycle='read_only'),count(*) FILTER (WHERE owner_started=1 OR owner_invoked=1),count(*) FILTER (WHERE state IN (
  -- codegen:InvocationExecutionState.active:start
  'prepared', 'waiting', 'running'
  -- codegen:InvocationExecutionState.active:end
)),count(*) FILTER (WHERE native_gap_json != ''),count(*) FILTER (WHERE status_code <> 0),COALESCE(MAX(
