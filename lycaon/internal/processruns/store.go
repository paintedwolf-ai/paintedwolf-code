package processruns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sync"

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

	mu sync.Mutex
	// owed holds the ends the database refused. Each write is retried, as it was
	// seen, before the next write of any run, before a read of the runs, and when
	// the app closes.
	owed map[Run]End
}

// New binds the store to the boot identity of this host process.
func New(database db.Handle, incarnation string, screen ScreenCommand) *Store {
	return &Store{database: database, incarnation: incarnation, screen: screen, owed: map[Run]End{}}
}

func (s *Store) Start(ctx context.Context, start Start) (Run, error) {
	ctx = context.WithoutCancel(ctx)
	_ = s.WriteOwed(ctx)
	run := Run{Handle: start.Handle, Attempt: 1, SessionID: start.SessionID}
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

// End attempts to persist the terminal outcome for run. If SQLite refuses the
// write, the end is held in the process-local owed map so live readers still
// observe it via Unrecorded and subsequent writes or WriteOwed can commit it.
// That fallback lasts only for the lifetime of this Store: if the host
// restarts before a retry succeeds, the persisted row stays unended and the
// next boot's RecoverLost marks it lost with ReasonEndUnknown.
func (s *Store) End(ctx context.Context, run Run, end End) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	_ = s.WriteOwed(ctx)
	wrote, err := s.writeEnd(ctx, run, end)
	if err != nil {
		s.mu.Lock()
		if _, ok := s.owed[run]; !ok {
			s.owed[run] = end
		}
		s.mu.Unlock()
	}
	return wrote, err
}

func (s *Store) WriteOwed(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	s.mu.Lock()
	owed := maps.Clone(s.owed)
	s.mu.Unlock()
	var refused error
	for run, end := range owed {
		if _, err := s.writeEnd(ctx, run, end); err != nil {
			refused = errors.Join(refused, err)
			continue
		}
		s.mu.Lock()
		delete(s.owed, run)
		s.mu.Unlock()
	}
	return refused
}

// Unrecorded returns, by handle, the ends of the session's runs that the
// database does not hold yet.
func (s *Store) Unrecorded(sessionID string) map[string]End {
	s.mu.Lock()
	defer s.mu.Unlock()
	ends := map[string]End{}
	for run, end := range s.owed {
		if run.SessionID == sessionID {
			ends[run.Handle] = end
		}
	}
	return ends
}

func (s *Store) writeEnd(ctx context.Context, run Run, end End) (bool, error) {
	exitCode := sql.NullInt64{}
	if end.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*end.ExitCode), Valid: true}
	}
	result, err := s.database.ExecContext(ctx, `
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
// record. This boot cannot know whether or how it ended, so the record says lost
// and leaves the time of the end and the refusals unknown.
func (s *Store) RecoverLost(ctx context.Context) error {
	_, err := s.database.ExecContext(ctx, `
		UPDATE process_runs
		SET outcome = ?, sub_state = ?, reason = ?
		WHERE incarnation != ? AND outcome IS NULL
	`, OutcomeLost, SubStateLost, ReasonEndUnknown, s.incarnation)
	if err != nil {
		return fmt.Errorf("recover lost process runs: %w", err)
	}
	return nil
}
