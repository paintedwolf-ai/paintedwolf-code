DELETE FROM prompt_submissions WHERE rowid IN (
  SELECT rowid FROM prompt_submissions
  WHERE status IN (
    -- codegen:PromptSubmissionStatus.terminal:start
    'complete', 'failed', 'interrupted', 'canceled'
    -- codegen:PromptSubmissionStatus.terminal:end
  )
    AND COALESCE(NULLIF(completed_at, ''), created_at) < ?
  ORDER BY rowid LIMIT ?
)
