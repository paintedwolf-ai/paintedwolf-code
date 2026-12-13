package db

import "context"

// BindWatchInvocation runs inside receipt creation, before tool execution.
// Keep the binding with the run, independent of turn and receipt retention.
// A mixed turn is not solely authored by a watch.
func (q *Queries) BindWatchInvocation(ctx context.Context, sessionID, messageID, callID string) error {
	if messageID == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx, `INSERT INTO watch_run_invocations(session_id,tool_call_id,run_id)
		SELECT m.session_id,?,COALESCE(r.run_id,w.run_id)
		FROM model_outputs m
		JOIN turn_attempts a ON a.id=m.turn_attempt_id
		LEFT JOIN turn_submissions t ON t.turn_id=a.turn_id AND t.position=0
		LEFT JOIN watch_runs r ON r.run_id=t.submission_id AND r.session_id=m.session_id
		LEFT JOIN worker_turns wt ON wt.turn_id=a.turn_id
		LEFT JOIN watch_run_workers w ON w.job_id=wt.worker_job_id
		WHERE m.session_id=? AND m.message_id=?
		  AND COALESCE(r.run_id,w.run_id) IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM turn_submissions other WHERE other.turn_id=a.turn_id AND other.position<>0)`,
		callID, sessionID, messageID)
	return err
}

// BindWatchWorker records the launching invocation in the job creation
// transaction. Sessions can be reused for unrelated jobs.
func (q *Queries) BindWatchWorker(ctx context.Context, jobID, parentSessionID, callID string) error {
	if parentSessionID == "" || callID == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx, `INSERT INTO watch_run_workers(job_id,run_id)
		SELECT ?,run_id FROM watch_run_invocations WHERE session_id=? AND tool_call_id=?`,
		jobID, parentSessionID, callID)
	return err
}
