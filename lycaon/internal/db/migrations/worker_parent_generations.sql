ALTER TABLE sessions ADD COLUMN worker_generation INTEGER NOT NULL DEFAULT 0 CHECK (worker_generation >= 0);

CREATE TRIGGER worker_parent_gen_jobs_insert AFTER INSERT ON worker_jobs
WHEN NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != ''
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_jobs_update AFTER UPDATE OF status, merge_status, child_session_id, parent_session_id ON worker_jobs
WHEN OLD.status IS NOT NEW.status
  OR OLD.merge_status IS NOT NEW.merge_status
  OR OLD.child_session_id IS NOT NEW.child_session_id
  OR OLD.parent_session_id IS NOT NEW.parent_session_id
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.parent_session_id
      AND NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != '';
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = OLD.parent_session_id
      AND OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
      AND OLD.parent_session_id IS NOT NEW.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_jobs_delete AFTER DELETE ON worker_jobs
WHEN OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = OLD.parent_session_id;
END;

CREATE TRIGGER worker_parent_gen_results_insert AFTER INSERT ON worker_results
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_deliveries_insert AFTER INSERT ON worker_outcome_deliveries
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_deliveries_delete AFTER DELETE ON worker_outcome_deliveries
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = OLD.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_insert AFTER INSERT ON worker_decisions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_update AFTER UPDATE OF job_id, decision_json ON worker_decisions
WHEN OLD.job_id IS NOT NEW.job_id OR OLD.decision_json IS NOT NEW.decision_json
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.job_id);
END;

CREATE TRIGGER worker_parent_gen_decisions_delete AFTER DELETE ON worker_decisions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = OLD.job_id);
END;

CREATE TRIGGER worker_parent_gen_workers_insert AFTER INSERT ON workers
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.session_id;
END;

CREATE TRIGGER worker_parent_gen_workers_update AFTER UPDATE OF closed_at, child_session_id, results_ahead ON workers
WHEN OLD.closed_at IS NOT NEW.closed_at
  OR OLD.child_session_id IS NOT NEW.child_session_id
  OR OLD.results_ahead IS NOT NEW.results_ahead
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = NEW.session_id;
END;

CREATE TRIGGER worker_parent_gen_stops_insert AFTER INSERT ON worker_stops
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_rounds_insert AFTER INSERT ON worker_rounds
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_rounds_update AFTER UPDATE OF settled_at, checkpoint_id, next_round, next_refused, next_refused_detail ON worker_rounds
WHEN OLD.settled_at IS NOT NEW.settled_at
  OR OLD.checkpoint_id IS NOT NEW.checkpoint_id
  OR OLD.next_round IS NOT NEW.next_round
  OR OLD.next_refused IS NOT NEW.next_refused
  OR OLD.next_refused_detail IS NOT NEW.next_refused_detail
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dispositions_insert AFTER INSERT ON worker_result_dispositions
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dispositions_update AFTER UPDATE OF accounted_at, change_state ON worker_result_dispositions
WHEN OLD.accounted_at IS NOT NEW.accounted_at OR OLD.change_state IS NOT NEW.change_state
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dependencies_insert AFTER INSERT ON worker_dependencies
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = NEW.worker_id);
END;

CREATE TRIGGER worker_parent_gen_dependencies_delete AFTER DELETE ON worker_dependencies
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT w.session_id FROM workers w WHERE w.id = OLD.worker_id);
END;

CREATE TRIGGER worker_parent_gen_prerequisites_insert AFTER INSERT ON worker_prerequisites
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = NEW.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_prerequisites_delete AFTER DELETE ON worker_prerequisites
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT j.parent_session_id FROM worker_jobs j WHERE j.id = OLD.worker_job_id);
END;

CREATE TRIGGER worker_parent_gen_checkpoints_insert AFTER INSERT ON checkpoints
WHEN NEW.status = 'pending'
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = NEW.session_id)
      AND id IS NOT NULL;
END;

CREATE TRIGGER worker_parent_gen_checkpoints_update AFTER UPDATE OF status ON checkpoints
WHEN OLD.status IS NOT NEW.status AND (OLD.status = 'pending' OR NEW.status = 'pending')
BEGIN
    UPDATE sessions SET worker_generation = worker_generation + 1
    WHERE id = (SELECT s.parent_session_id FROM sessions s WHERE s.id = NEW.session_id)
      AND id IS NOT NULL;
END;
