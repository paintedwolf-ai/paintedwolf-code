ALTER TABLE worker_rounds ADD COLUMN started_by TEXT NOT NULL DEFAULT 'dispatch' CHECK (started_by IN ('dispatch', 'instruction', 'continuation'));
ALTER TABLE worker_rounds ADD COLUMN next_round INTEGER;
ALTER TABLE worker_rounds ADD COLUMN next_refused TEXT NOT NULL DEFAULT '' CHECK (next_refused IN ('', 'spend_limit', 'workflow_stopped', 'approval_withdrawn', 'results_waiting', 'result_unsealed', 'write_overlap'));
DROP TRIGGER worker_rounds_settled_once;
-- Only a failed or stopped round whose files were kept can acquire a checkpoint after settlement.
CREATE VIEW worker_kept_workspaces AS
SELECT j.id, j.workspace_relpath, r.ordinal, r.worker_id
FROM worker_jobs j
LEFT JOIN worker_rounds r ON r.job_id = j.id
WHERE j.workspace_relpath IS NOT NULL AND j.workspace_relpath != ''
  AND j.merge_status = 'aborted' AND j.status IN (
    -- codegen:WorkerStatus.unsuccessful:start
    'failed', 'canceled'
    -- codegen:WorkerStatus.unsuccessful:end
  )
  AND CASE WHEN json_valid(j.result_json) THEN COALESCE(json_extract(j.result_json, '$.unsaved_changes'), '') != '' ELSE 0 END
  AND NOT EXISTS (
    SELECT 1 FROM worker_jobs live
    WHERE live.workspace_relpath = j.workspace_relpath AND live.status NOT IN (
      -- codegen:WorkerStatus.terminal:start
      'complete', 'failed', 'canceled'
      -- codegen:WorkerStatus.terminal:end
    )
  );

CREATE TRIGGER worker_rounds_settled_once BEFORE UPDATE ON worker_rounds
WHEN NEW.worker_id IS NOT OLD.worker_id OR NEW.ordinal IS NOT OLD.ordinal
    OR NEW.job_id IS NOT OLD.job_id OR NEW.operation_id IS NOT OLD.operation_id
    OR (OLD.preparation_generation != 0 AND NEW.preparation_generation != OLD.preparation_generation)
    OR (OLD.settled_at IS NOT NULL AND (
        OLD.checkpoint_id IS NOT '' OR COALESCE(TRIM(NEW.checkpoint_id), '') = ''
        OR NEW.settled_at IS NOT OLD.settled_at OR NEW.start_checkpoint_id IS NOT OLD.start_checkpoint_id
        OR NEW.instruction_first_seq IS NOT OLD.instruction_first_seq OR NEW.instruction_last_seq IS NOT OLD.instruction_last_seq
        OR NEW.execution_target IS NOT OLD.execution_target OR NEW.review_subject_json IS NOT OLD.review_subject_json
        OR NEW.created_at IS NOT OLD.created_at OR NEW.legacy_folder_holders IS NOT OLD.legacy_folder_holders
        OR NEW.preparation_generation IS NOT OLD.preparation_generation OR NEW.brief IS NOT OLD.brief
        OR NEW.started_by IS NOT OLD.started_by OR NEW.next_round IS NOT OLD.next_round OR NEW.next_refused IS NOT OLD.next_refused
        OR NOT EXISTS (
            SELECT 1 FROM worker_kept_workspaces k WHERE k.id = OLD.job_id
            AND NOT EXISTS (
                SELECT 1 FROM worker_kept_workspaces other
                WHERE other.workspace_relpath = k.workspace_relpath AND other.id != k.id
                  AND (other.worker_id IS NOT k.worker_id OR other.ordinal >= k.ordinal)
            )
        )
    ))
BEGIN SELECT RAISE(ABORT, 'a settled round is immutable'); END;
