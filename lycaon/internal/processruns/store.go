package processruns

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ScreenCommand returns the start's command as it may be stored and shown.
type ScreenCommand func(ctx context.Context, start Start) string

// Store is the recorder over the main database.
type Store struct {
	database    db.Handle
	incarnation string
	screen      ScreenCommand
}

// New binds the store to the boot identity of this host process.
func New(database db.Handle, incarnation string, screen ScreenCommand) *Store {
	return &Store{database: database, incarnation: incarnation, screen: screen}
}

func (s *Store) Start(ctx context.Context, start Start) (Run, error) {
	ctx = context.WithoutCancel(ctx)
	run := Run{Handle: start.Handle, Attempt: 1}
	phase := PhaseStarting
	if start.Running {
		phase = PhaseRunning
	}
	_, err := s.database.ExecContext(ctx, `
		INSERT INTO process_runs (handle, attempt, session_id, incarnation, kind, mode, tool, command, started_at, phase)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, run.Handle, run.Attempt, start.SessionID, s.incarnation, start.Kind,
		sql.NullString{String: start.Mode, Valid: start.Mode != ""}, sql.NullString{String: start.Tool, Valid: start.Tool != ""},
		s.screen(ctx, start), timelayout.Format(start.StartedAt), phase)
	if err != nil {
		return Run{}, fmt.Errorf("record process start: %w", err)
	}
	return run, nil
}

func (s *Store) Running(ctx context.Context, run Run) error {
	_, err := s.database.ExecContext(context.WithoutCancel(ctx), `
		UPDATE process_runs SET phase = 'running'
		WHERE handle = ? AND attempt = ? AND incarnation = ? AND phase = 'starting'
	`, run.Handle, run.Attempt, s.incarnation)
	if err != nil {
		return fmt.Errorf("record running process: %w", err)
	}
	return nil
}

func (s *Store) End(ctx context.Context, run Run, end End) (bool, error) {
	exitCode := sql.NullInt64{}
	if end.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*end.ExitCode), Valid: true}
	}
	rejected := sql.NullString{}
	if len(end.RejectionCodes) > 0 {
		encoded, err := json.Marshal(end.RejectionCodes)
		if err != nil {
			return false, fmt.Errorf("encode rejection codes: %w", err)
		}
		rejected = sql.NullString{String: string(encoded), Valid: true}
	}
	result, err := s.database.ExecContext(context.WithoutCancel(ctx), `
		UPDATE process_runs
		SET phase = 'ended', ended_at = ?, outcome = ?, sub_state = ?, reason = ?, failure = ?, rejection_codes = ?, exit_code = ?, signal = ?, refusals = ?
		WHERE handle = ? AND attempt = ? AND incarnation = ? AND phase != 'ended'
	`, timelayout.Format(end.At), end.Outcome, end.SubState,
		sql.NullString{String: string(end.Reason), Valid: end.Reason != ""},
		sql.NullString{String: end.Failure, Valid: end.Failure != ""}, rejected, exitCode,
		sql.NullString{String: end.Signal, Valid: end.Signal != ""}, end.Refusals,
		run.Handle, run.Attempt, s.incarnation)
	if err != nil {
		return false, fmt.Errorf("record process end: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// RecoverLost ends every attempt that an earlier boot left without a terminal
// record. Its process may still be alive, so the record says lost, never
// stopped.
func (s *Store) RecoverLost(ctx context.Context) error {
	_, err := s.database.ExecContext(ctx, `
		UPDATE process_runs
		SET phase = 'ended', ended_at = ?, outcome = ?, sub_state = ?, reason = ?
		WHERE incarnation != ? AND phase != 'ended'
	`, timelayout.Format(time.Now()), OutcomeLost, SubStateLost, ReasonHostRestarted, s.incarnation)
	if err != nil {
		return fmt.Errorf("recover lost process runs: %w", err)
	}
	return nil
}
