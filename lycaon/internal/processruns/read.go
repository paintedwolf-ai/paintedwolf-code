package processruns

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
)

// Task is one handle's row, read from its current attempt.
type Task struct {
	ID             string
	State          questionledgers.TaskState
	SubState       SubState
	Outcome        Outcome
	Reason         Reason
	CurrentAttempt int
	StartedAt      time.Time
	// Unrecorded means the database does not hold the end yet.
	Unrecorded bool
}

// Live is what only the running host knows about a job.
type Live struct {
	// Refusals is nil when reports of them were lost.
	Refusals *int
	// LastWrite is on the host's monotonic clock, and nil before the program
	// writes.
	LastWrite *time.Duration
	// End is the end of a job whose terminal record could not be written.
	End *End
}

// Moment is what one statement knows of the commands: a snapshot of the
// database, and what the host running them knew as it began. A command that
// ends later still runs in all that the statement reads, and one that has ended
// has written nothing after its session's number in Output.
type Moment struct {
	Tx *sql.Tx
	// Live and Output are keyed by session.
	Live   map[string]map[string]Live
	Output map[string]uint64
	// Clock is the time on the host's monotonic clock.
	Clock time.Duration
}

// Details is one handle's process facts, read from its current attempt.
type Details struct {
	ID          string
	Incarnation string
	Mode        string
	Command     string
	ExitCode    *int
	Signal      string
	// Refusals is nil when nobody counted them to the end: for a running job
	// that no host tracks, for a lost one and when reports were lost.
	Refusals  *int
	Reason    Reason
	Failure   string
	StartedAt time.Time
	// EndedAt is nil also for a lost job, whose end nobody saw.
	EndedAt *time.Time
	// Unrecorded means the database does not hold the end yet.
	Unrecorded bool
	// Quiet is nil before the program first writes and when no host knows.
	Quiet *time.Duration
}

const currentAttempts = `
	FROM process_runs AS run
	WHERE run.session_id = ? AND (? = '' OR run.handle = ?) AND NOT EXISTS (
		SELECT 1 FROM process_runs AS newer
		WHERE newer.handle = run.handle AND newer.attempt > run.attempt
	)
	ORDER BY run.started_at, run.handle`

// Tasks reads the session's handles in start order, or only the one handle
// names.
func Tasks(ctx context.Context, at Moment, sessionID, handle string) ([]Task, error) {
	live := at.Live[sessionID]
	rows, err := at.Tx.QueryContext(ctx, `
		SELECT handle, attempt, outcome IS NOT NULL, COALESCE(sub_state, ''), COALESCE(outcome, ''), COALESCE(reason, ''), started_at`+
		currentAttempts, sessionID, handle, handle)
	if err != nil {
		return nil, fmt.Errorf("read process tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tasks []Task
	for rows.Next() {
		task := Task{State: questionledgers.TaskRunning}
		var (
			ended     bool
			startedAt string
		)
		if err := rows.Scan(&task.ID, &task.CurrentAttempt, &ended, &task.SubState, &task.Outcome, &task.Reason, &startedAt); err != nil {
			return nil, fmt.Errorf("read process task: %w", err)
		}
		if task.StartedAt, err = db.ParseTime(startedAt); err != nil {
			return nil, fmt.Errorf("read start of %s: %w", task.ID, err)
		}
		if end := live[task.ID].End; end != nil && !ended {
			ended, task.Unrecorded, task.SubState, task.Outcome, task.Reason = true, true, end.SubState, end.Outcome, end.Reason
		}
		if ended {
			task.State = questionledgers.TaskDone
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// ReadDetails reads the session's process facts.
func ReadDetails(ctx context.Context, at Moment, sessionID string) ([]Details, error) {
	live, now := at.Live[sessionID], at.Clock
	rows, err := at.Tx.QueryContext(ctx, `
		SELECT handle, incarnation, mode, command, exit_code, COALESCE(signal, ''), refusals,
			COALESCE(reason, ''), COALESCE(failure, ''), started_at, ended_at, COALESCE(sub_state, '')`+
		currentAttempts, sessionID, "", "")
	if err != nil {
		return nil, fmt.Errorf("read process details: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var all []Details
	for rows.Next() {
		var (
			d         Details
			exitCode  sql.NullInt64
			recorded  sql.NullInt64
			startedAt string
			endedAt   sql.NullString
			subState  SubState
		)
		if err := rows.Scan(&d.ID, &d.Incarnation, &d.Mode, &d.Command, &exitCode, &d.Signal, &recorded,
			&d.Reason, &d.Failure, &startedAt, &endedAt, &subState); err != nil {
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
		run, tracked := live[d.ID]
		switch {
		case subState == SubStateLost:
		case endedAt.Valid:
			if recorded.Valid {
				d.Refusals = new(int(recorded.Int64))
			}
		case run.End != nil:
			end := *run.End
			d.ExitCode, d.Signal, d.Reason, d.Failure = end.ExitCode, end.Signal, end.Reason, end.Failure
			d.Refusals, d.EndedAt, d.Unrecorded = end.Refusals, &end.At, true
		case tracked:
			d.Refusals = run.Refusals
		}
		if tracked && run.LastWrite != nil && subState != SubStateLost {
			quiet := max(0, now-*run.LastWrite)
			d.Quiet = &quiet
		}
		all = append(all, d)
	}
	return all, rows.Err()
}

// EndedAttempt is one attempt's terminal record.
// The time of a lost attempt is zero, because nobody knows it.
type EndedAttempt struct {
	End
	Mode    string
	Command string
}

// ReadEnded reads one attempt that has ended.
func ReadEnded(ctx context.Context, conn db.DBTX, handle string, attempt int) (EndedAttempt, error) {
	var (
		run      EndedAttempt
		exitCode sql.NullInt64
		endedAt  sql.NullString
	)
	err := conn.QueryRowContext(ctx, `
		SELECT mode, command, ended_at, sub_state, outcome, COALESCE(reason, ''), COALESCE(failure, ''),
			exit_code, COALESCE(signal, ''), refusals
		FROM process_runs WHERE handle = ? AND attempt = ? AND outcome IS NOT NULL
	`, handle, attempt).Scan(&run.Mode, &run.Command, &endedAt, &run.SubState, &run.Outcome, &run.Reason, &run.Failure,
		&exitCode, &run.Signal, &run.Refusals)
	if err == nil && endedAt.Valid {
		run.At, err = db.ParseTime(endedAt.String)
	}
	if err != nil {
		return EndedAttempt{}, fmt.Errorf("read end of %s attempt %d: %w", handle, attempt, err)
	}
	if exitCode.Valid {
		code := int(exitCode.Int64)
		run.ExitCode = &code
	}
	return run, nil
}
