CREATE TABLE worker_parent_generations (
    parent_session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    generation INTEGER NOT NULL DEFAULT 0 CHECK (generation >= 0)
) STRICT, WITHOUT ROWID;

CREATE TRIGGER worker_parent_gen_jobs_insert AFTER INSERT ON worker_jobs
WHEN NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != ''
  AND EXISTS (SELECT 1 FROM sessions WHERE id = NEW.parent_session_id)
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    VALUES (NEW.parent_session_id, 1)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_jobs_update AFTER UPDATE OF status, merge_status, child_session_id, parent_session_id ON worker_jobs
WHEN OLD.status IS NOT NEW.status
  OR OLD.merge_status IS NOT NEW.merge_status
  OR OLD.child_session_id IS NOT NEW.child_session_id
  OR OLD.parent_session_id IS NOT NEW.parent_session_id
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT NEW.parent_session_id, 1
    WHERE NEW.parent_session_id IS NOT NULL AND NEW.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = NEW.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT OLD.parent_session_id, 1
    WHERE OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
      AND OLD.parent_session_id IS NOT NEW.parent_session_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = OLD.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_jobs_delete AFTER DELETE ON worker_jobs
WHEN OLD.parent_session_id IS NOT NULL AND OLD.parent_session_id != ''
  AND EXISTS (SELECT 1 FROM sessions WHERE id = OLD.parent_session_id)
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    VALUES (OLD.parent_session_id, 1)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_results_insert AFTER INSERT ON worker_results
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = NEW.worker_job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_deliveries_insert AFTER INSERT ON worker_outcome_deliveries
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = NEW.worker_job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_deliveries_delete AFTER DELETE ON worker_outcome_deliveries
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = OLD.worker_job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_decisions_insert AFTER INSERT ON worker_decisions
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = NEW.job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_decisions_update AFTER UPDATE OF job_id, decision_json ON worker_decisions
WHEN OLD.job_id IS NOT NEW.job_id OR OLD.decision_json IS NOT NEW.decision_json
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = NEW.job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_decisions_delete AFTER DELETE ON worker_decisions
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = OLD.job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_workers_insert AFTER INSERT ON workers
WHEN EXISTS (SELECT 1 FROM sessions WHERE id = NEW.session_id)
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    VALUES (NEW.session_id, 1)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_workers_update AFTER UPDATE OF closed_at, child_session_id ON workers
WHEN (OLD.closed_at IS NOT NEW.closed_at OR OLD.child_session_id IS NOT NEW.child_session_id)
  AND EXISTS (SELECT 1 FROM sessions WHERE id = NEW.session_id)
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    VALUES (NEW.session_id, 1)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_rounds_insert AFTER INSERT ON worker_rounds
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = NEW.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_rounds_update AFTER UPDATE OF settled_at, checkpoint_id ON worker_rounds
WHEN OLD.settled_at IS NOT NEW.settled_at OR OLD.checkpoint_id IS NOT NEW.checkpoint_id
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = NEW.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_dispositions_insert AFTER INSERT ON worker_result_dispositions
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = NEW.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_dispositions_update AFTER UPDATE OF accounted_at, change_state ON worker_result_dispositions
WHEN OLD.accounted_at IS NOT NEW.accounted_at OR OLD.change_state IS NOT NEW.change_state
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = NEW.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_dependencies_insert AFTER INSERT ON worker_dependencies
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = NEW.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_dependencies_delete AFTER DELETE ON worker_dependencies
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT w.session_id, 1
    FROM workers w
    WHERE w.id = OLD.worker_id
      AND EXISTS (SELECT 1 FROM sessions WHERE id = w.session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_prerequisites_insert AFTER INSERT ON worker_prerequisites
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = NEW.worker_job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_prerequisites_delete AFTER DELETE ON worker_prerequisites
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT j.parent_session_id, 1
    FROM worker_jobs j
    WHERE j.id = OLD.worker_job_id
      AND j.parent_session_id IS NOT NULL AND j.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions WHERE id = j.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_checkpoints_insert AFTER INSERT ON checkpoints
WHEN NEW.status = 'pending'
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT s.parent_session_id, 1
    FROM sessions s
    WHERE s.id = NEW.session_id
      AND s.parent_session_id IS NOT NULL AND s.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions p WHERE p.id = s.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;

CREATE TRIGGER worker_parent_gen_checkpoints_update AFTER UPDATE OF status ON checkpoints
WHEN OLD.status IS NOT NEW.status AND (OLD.status = 'pending' OR NEW.status = 'pending')
BEGIN
    INSERT INTO worker_parent_generations(parent_session_id, generation)
    SELECT s.parent_session_id, 1
    FROM sessions s
    WHERE s.id = NEW.session_id
      AND s.parent_session_id IS NOT NULL AND s.parent_session_id != ''
      AND EXISTS (SELECT 1 FROM sessions p WHERE p.id = s.parent_session_id)
    ON CONFLICT(parent_session_id) DO UPDATE SET generation = generation + 1;
END;
