package processruns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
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
	command := s.screen(ctx, start)
	err := db.InTx(ctx, s.database, db.New(s.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at, phase)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, run.Handle, run.Attempt, start.SessionID, s.incarnation, start.Mode, start.Backgrounded,
			command, timelayout.Format(start.StartedAt), phase); err != nil {
			return err
		}
		return questionledgers.RecordTaskStartedTx(ctx, tx, questionledgers.TaskKindProcess, run.Handle)
	})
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

// recipient is the session that started a run and how the run reports to it.
type recipient struct {
	session      string
	backgrounded bool
}

// Background also records what the session is owed when the run ended before
// its starting call returned.
func (s *Store) Background(ctx context.Context, run Run) error {
	ctx = context.WithoutCancel(ctx)
	err := db.InTx(ctx, s.database, db.New(s.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		var (
			to      recipient
			endedAt sql.NullString
			end     End
		)
		err := tx.QueryRowContext(ctx, `
			UPDATE process_runs SET backgrounded = 1
			WHERE handle = ? AND attempt = ? AND incarnation = ? AND backgrounded = 0
			RETURNING session_id, backgrounded, ended_at, COALESCE(sub_state, ''), COALESCE(reason, ''), refusals
		`, run.Handle, run.Attempt, s.incarnation).Scan(&to.session, &to.backgrounded, &endedAt, &end.SubState, &end.Reason, &end.UnshownRefusals)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !endedAt.Valid) {
			return nil
		}
		if err != nil {
			return err
		}
		if end.At, err = db.ParseTime(endedAt.String); err != nil {
			return err
		}
		return openOwed(ctx, tx, to, run, end)
	})
	if err != nil {
		return fmt.Errorf("record backgrounded process: %w", err)
	}
	return nil
}

func (s *Store) End(ctx context.Context, run Run, end End) (bool, error) {
	return s.end(ctx, run, end, true)
}

// end writes the first terminal record of an attempt of this boot, or of an
// earlier one, and what its session is owed for it.
func (s *Store) end(ctx context.Context, run Run, end End, thisBoot bool) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	exitCode := sql.NullInt64{}
	if end.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*end.ExitCode), Valid: true}
	}
	wrote := false
	err := db.InTx(ctx, s.database, db.New(s.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		var to recipient
		err := tx.QueryRowContext(ctx, `
			UPDATE process_runs
			SET phase = 'ended', ended_at = ?, outcome = ?, sub_state = ?, reason = ?, failure = ?, exit_code = ?, signal = ?, refusals = ?
			WHERE handle = ? AND attempt = ? AND (incarnation = ?) = ? AND phase != 'ended'
			RETURNING session_id, backgrounded
		`, timelayout.Format(end.At), end.Outcome, end.SubState,
			sql.NullString{String: string(end.Reason), Valid: end.Reason != ""},
			sql.NullString{String: end.Failure, Valid: end.Failure != ""}, exitCode,
			sql.NullString{String: end.Signal, Valid: end.Signal != ""}, end.Refusals,
			run.Handle, run.Attempt, s.incarnation, thisBoot).Scan(&to.session, &to.backgrounded)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		wrote = true
		if err := questionledgers.RecordTaskSettledTx(ctx, tx, questionledgers.TaskKindProcess, run.Handle); err != nil {
			return err
		}
		return openOwed(ctx, tx, to, run, end)
	})
	if err != nil {
		return false, fmt.Errorf("record process end: %w", err)
	}
	return wrote, nil
}

func openOwed(ctx context.Context, tx *sql.Tx, to recipient, run Run, end End) error {
	if !to.backgrounded || !end.owed() {
		return nil
	}
	return owedresults.OpenProcessTx(ctx, tx, to.session, run.Handle, int64(run.Attempt), end.At)
}

// RecoverLost ends every attempt that an earlier boot left without a terminal
// record. Its process may still be alive, so the record says lost, never
// stopped. A run whose end cannot be recorded does not keep the others open.
func (s *Store) RecoverLost(ctx context.Context) error {
	open, err := s.openInEarlierBoots(ctx)
	if err != nil {
		return fmt.Errorf("list lost process runs: %w", err)
	}
	end := End{SubState: SubStateLost, Outcome: OutcomeLost, Reason: ReasonHostRestarted, At: time.Now()}
	var failed []error
	for _, run := range open {
		if _, err := s.end(ctx, run, end, false); err != nil {
			failed = append(failed, fmt.Errorf("%s attempt %d: %w", run.Handle, run.Attempt, err))
		}
	}
	return errors.Join(failed...)
}

func (s *Store) openInEarlierBoots(ctx context.Context) ([]Run, error) {
	rows, err := s.database.QueryContext(ctx, `
		SELECT handle, attempt FROM process_runs WHERE incarnation != ? AND phase != 'ended' ORDER BY handle, attempt
	`, s.incarnation)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var open []Run
	for rows.Next() {
		var run Run
		if err := rows.Scan(&run.Handle, &run.Attempt); err != nil {
			return nil, err
		}
		open = append(open, run)
	}
	return open, rows.Err()
}
