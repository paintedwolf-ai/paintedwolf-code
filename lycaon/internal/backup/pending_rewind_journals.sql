SELECT id,session_id,anchor_message_id,project_dir FROM rewind_operations WHERE status IN (
  -- codegen:RewindStatus.holds_project:start
  'prepared', 'applying', 'files_applied', 'diverged'
  -- codegen:RewindStatus.holds_project:end
)
