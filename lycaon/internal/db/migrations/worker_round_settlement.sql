ALTER TABLE worker_rounds ADD COLUMN started_by TEXT NOT NULL DEFAULT 'dispatch' CHECK (started_by IN ('dispatch', 'instruction', 'continuation'));
ALTER TABLE worker_rounds ADD COLUMN next_round INTEGER;
ALTER TABLE worker_rounds ADD COLUMN next_refused TEXT NOT NULL DEFAULT '' CHECK (next_refused IN ('', 'spend_limit', 'workflow_stopped', 'approval_withdrawn', 'results_waiting', 'result_unsealed', 'write_overlap', 'coordination_profile_required', 'instructions_unreadable'));
ALTER TABLE worker_rounds ADD COLUMN next_refused_detail TEXT NOT NULL DEFAULT '' CHECK (next_refused_detail = '' OR json_valid(next_refused_detail));
