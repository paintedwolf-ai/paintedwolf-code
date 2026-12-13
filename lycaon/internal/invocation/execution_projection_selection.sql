((?='completed' AND e.effect_certainty='completed') OR (?='uncertain' AND e.effect_certainty IN (
  -- codegen:InvocationEffectCertainty.uncertain:start
  'attempted', 'unknown'
  -- codegen:InvocationEffectCertainty.uncertain:end
)) OR (?='stopped' AND (e.host_stop_code<>'' OR e.stop_code<>'' OR e.state IN (
  -- codegen:InvocationExecutionState.stopped:start
  'refused', 'failed', 'interrupted'
  -- codegen:InvocationExecutionState.stopped:end
))) OR (?='nonzero' AND e.status_code <> 0))
