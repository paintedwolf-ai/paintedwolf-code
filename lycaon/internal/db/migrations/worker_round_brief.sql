ALTER TABLE worker_rounds ADD COLUMN brief TEXT NOT NULL DEFAULT '';
DROP TRIGGER worker_rounds_settled_once;
CREATE TRIGGER worker_rounds_settled_once BEFORE UPDATE ON worker_rounds
WHEN (OLD.settled_at IS NOT NULL AND (OLD.checkpoint_id != '' OR NEW.checkpoint_id = '' OR NEW.settled_at IS NOT OLD.settled_at))
    OR NEW.worker_id IS NOT OLD.worker_id OR NEW.ordinal IS NOT OLD.ordinal
    OR NEW.job_id IS NOT OLD.job_id OR NEW.instruction_first_seq IS NOT OLD.instruction_first_seq
    OR NEW.instruction_last_seq IS NOT OLD.instruction_last_seq OR NEW.execution_target IS NOT OLD.execution_target
    OR NEW.review_subject_json IS NOT OLD.review_subject_json OR NEW.operation_id IS NOT OLD.operation_id
    OR NEW.created_at IS NOT OLD.created_at OR NEW.brief IS NOT OLD.brief
BEGIN SELECT RAISE(ABORT, 'a settled round is immutable'); END;
