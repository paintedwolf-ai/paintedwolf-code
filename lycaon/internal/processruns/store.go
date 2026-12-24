package processruns

import (
	"context"
	"database/sql"
	"fmt"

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
	_, err := s.database.ExecContext(ctx, `
		INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, command, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, run.Handle, run.Attempt, start.SessionID, s.incarnation, start.Mode,
		s.screen(ctx, start), timelayout.Format(start.StartedAt))
	if err != nil {
		return Run{}, fmt.Errorf("record process start: %w", err)
	}
	return run, nil
}

func (s *Store) End(ctx context.Context, run Run, end End) (bool, error) {
	exitCode := sql.NullInt64{}
	if end.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*end.ExitCode), Valid: true}
	}
	result, err := s.database.ExecContext(context.WithoutCancel(ctx), `
		UPDATE process_runs
		SET ended_at = ?, outcome = ?, sub_state = ?, reason = ?, failure = ?, exit_code = ?, signal = ?, refusals = ?
		WHERE handle = ? AND attempt = ? AND incarnation = ? AND outcome IS NULL
	`, timelayout.Format(end.At), end.Outcome, end.SubState,
		sql.NullString{String: string(end.Reason), Valid: end.Reason != ""},
		sql.NullString{String: end.Failure, Valid: end.Failure != ""}, exitCode,
		sql.NullString{String: end.Signal, Valid: end.Signal != ""}, end.Refusals,
		run.Handle, run.Attempt, s.incarnation)
	if err != nil {
		return false, fmt.Errorf("record process end: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

// RecoverLost ends every attempt that an earlier boot left without a terminal
// record. Nobody saw it end and its process may still be alive, so the record
// says lost and leaves the time of the end and the refusals unknown.
func (s *Store) RecoverLost(ctx context.Context) error {
	_, err := s.database.ExecContext(ctx, `
		UPDATE process_runs
		SET outcome = ?, sub_state = ?, reason = ?
		WHERE incarnation != ? AND outcome IS NULL
	`, OutcomeLost, SubStateLost, ReasonHostRestarted, s.incarnation)
	if err != nil {
		return fmt.Errorf("recover lost process runs: %w", err)
	}
	return nil
}
