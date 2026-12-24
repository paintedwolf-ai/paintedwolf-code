(state NOT IN (
  -- codegen:InvocationExecutionState.unadmitted:start
  'prepared', 'refused'
  -- codegen:InvocationExecutionState.unadmitted:end
) OR owner_started=1 OR approval_ref<>'' OR effect_certainty IN (
  -- codegen:InvocationEffectCertainty.possible:start
  'completed', 'attempted', 'unknown'
  -- codegen:InvocationEffectCertainty.possible:end
))
