package processruns

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// TaskState is a run's place in the shared task vocabulary.
type TaskState string

const (
	TaskRunning TaskState = "running"
	TaskDone    TaskState = "done"
)

// Task is one handle's row, read from its current attempt.
type Task struct {
	ID             string
	Kind           Kind
	State          TaskState
	SubState       SubState
	Outcome        Outcome
	Reason         Reason
	CurrentAttempt int
}

// Live is what only the running host knows about a job.
type Live struct {
	Refusals int
	// LastWrite is on the host's monotonic clock, and nil before the program
	// writes.
	LastWrite *time.Duration
}

// Details is one handle's process facts, read from its current attempt.
type Details struct {
	ID          string
	Incarnation string
	Mode        string
	// Tool is the tool a held call runs, and empty for a process.
	Tool     string
	Command  string
	ExitCode *int
	Signal   string
	// Refusals is nil for a running job whose host no longer tracks it.
	Refusals       *int
	Reason         Reason
	Failure        string
	RejectionCodes []string
	StartedAt      time.Time
	EndedAt        *time.Time
	// Quiet is nil before the program first writes and when no host knows.
	Quiet *time.Duration
}

const currentAttempts = `
	FROM process_runs AS run
	WHERE run.session_id = ? AND NOT EXISTS (
		SELECT 1 FROM process_runs AS newer
		WHERE newer.handle = run.handle AND newer.attempt > run.attempt
	)
	ORDER BY run.started_at, run.handle`

// Tasks reads the session's handles in start order.
func Tasks(ctx context.Context, tx *sql.Tx, sessionID string) ([]Task, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT handle, attempt, kind, phase = 'ended', COALESCE(sub_state, ''), COALESCE(outcome, ''), COALESCE(reason, '')`+
		currentAttempts, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read process tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tasks []Task
	for rows.Next() {
		task := Task{State: TaskRunning}
		var ended bool
		if err := rows.Scan(&task.ID, &task.CurrentAttempt, &task.Kind, &ended, &task.SubState, &task.Outcome, &task.Reason); err != nil {
			return nil, fmt.Errorf("read process task: %w", err)
		}
		if ended {
			task.State = TaskDone
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// ReadDetails reads the session's process facts. live and now come from the
// host that is running the jobs, on one monotonic clock.
func ReadDetails(ctx context.Context, tx *sql.Tx, sessionID string, live map[string]Live, now time.Duration) ([]Details, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT handle, incarnation, COALESCE(mode, ''), COALESCE(tool, ''), command, exit_code, COALESCE(signal, ''), refusals,
			COALESCE(reason, ''), COALESCE(failure, ''), rejection_codes, started_at, ended_at, kind, COALESCE(sub_state, '')`+
		currentAttempts, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read process details: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var all []Details
	for rows.Next() {
		var (
			d         Details
			exitCode  sql.NullInt64
			recorded  int
			startedAt string
			rejected  sql.NullString
			endedAt   sql.NullString
			kind      Kind
			subState  SubState
		)
		if err := rows.Scan(&d.ID, &d.Incarnation, &d.Mode, &d.Tool, &d.Command, &exitCode, &d.Signal, &recorded,
			&d.Reason, &d.Failure, &rejected, &startedAt, &endedAt, &kind, &subState); err != nil {
			return nil, fmt.Errorf("read process detail: %w", err)
		}
		if exitCode.Valid {
			code := int(exitCode.Int64)
			d.ExitCode = &code
		}
		if d.StartedAt, err = time.Parse(time.RFC3339Nano, startedAt); err != nil {
			return nil, fmt.Errorf("read start of %s: %w", d.ID, err)
		}
		if endedAt.Valid {
			at, err := time.Parse(time.RFC3339Nano, endedAt.String)
			if err != nil {
				return nil, fmt.Errorf("read end of %s: %w", d.ID, err)
			}
			d.EndedAt = &at
		}
		if rejected.Valid {
			if err := json.Unmarshal([]byte(rejected.String), &d.RejectionCodes); err != nil {
				return nil, fmt.Errorf("read rejection codes of %s: %w", d.ID, err)
			}
		}
		run, tracked := live[d.ID]
		switch {
		case endedAt.Valid || kind == KindHeldCall:
			d.Refusals = &recorded
		case tracked:
			d.Refusals = &run.Refusals
		}
		if tracked && run.LastWrite != nil && subState != SubStateLost {
			quiet := max(0, now-*run.LastWrite)
			d.Quiet = &quiet
		}
		all = append(all, d)
	}
	return all, rows.Err()
}
