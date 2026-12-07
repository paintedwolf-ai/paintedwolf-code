ALTER TABLE messages ADD COLUMN worker_assignment_json TEXT CHECK (worker_assignment_json = '' OR json_valid(worker_assignment_json));
ALTER TABLE messages ADD COLUMN decision_answer_json TEXT CHECK (decision_answer_json = '' OR json_valid(decision_answer_json));
ALTER TABLE worker_jobs ADD COLUMN assignment TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_decisions ADD COLUMN request_tool_call_id TEXT NOT NULL DEFAULT '';
