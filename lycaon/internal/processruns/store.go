package processruns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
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

	mu sync.Mutex
	// owed holds the ends the database refused. Each is written, as it was seen,
	// before the next write of any run, before a read of the runs, and when the
	// app closes.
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
	command := s.screen(ctx, start)
	err := db.InTx(ctx, s.database, db.New(s.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, run.Handle, run.Attempt, start.SessionID, s.incarnation, start.Mode, start.Backgrounded,
			command, timelayout.Format(start.StartedAt)); err != nil {
			return err
		}
		return questionledgers.RecordTaskStartedTx(ctx, tx, questionledgers.TaskKindProcess, run.Handle)
	})
	if err != nil {
		return Run{}, fmt.Errorf("record process start: %w", err)
	}
	return run, nil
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
			RETURNING session_id, backgrounded, ended_at, COALESCE(sub_state, ''), COALESCE(reason, ''), COALESCE(refusals, 0)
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
	ctx = context.WithoutCancel(ctx)
	_ = s.WriteOwed(ctx)
	wrote, err := s.writeEnd(ctx, run, end, true)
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
		if _, err := s.writeEnd(ctx, run, end, true); err != nil {
			refused = errors.Join(refused, err)
			continue
		}
		s.mu.Lock()
		delete(s.owed, run)
		s.mu.Unlock()
	}
	return refused
}

// Unrecorded returns the ends that the database does not hold yet.
func (s *Store) Unrecorded() map[Run]End {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.owed)
}

// writeEnd writes the first terminal record of an attempt of this boot, or of
// an earlier one, and what its session is owed for it.
func (s *Store) writeEnd(ctx context.Context, run Run, end End, thisBoot bool) (bool, error) {
	exitCode := sql.NullInt64{}
	if end.ExitCode != nil {
		exitCode = sql.NullInt64{Int64: int64(*end.ExitCode), Valid: true}
	}
	at, refusals := sql.NullString{String: timelayout.Format(end.At), Valid: true}, end.Refusals
	if end.SubState == SubStateLost {
		// At is when the app found the run lost.
		at, refusals = sql.NullString{}, nil
	}
	wrote := false
	err := db.InTx(ctx, s.database, db.New(s.database), nil, func(_ *db.Queries, tx *sql.Tx) error {
		var to recipient
		err := tx.QueryRowContext(ctx, `
			UPDATE process_runs
			SET ended_at = ?, outcome = ?, sub_state = ?, reason = ?, failure = ?, exit_code = ?, signal = ?, refusals = ?
			WHERE handle = ? AND attempt = ? AND (incarnation = ?) = ? AND outcome IS NULL
			RETURNING session_id, backgrounded
		`, at, end.Outcome, end.SubState,
			sql.NullString{String: string(end.Reason), Valid: end.Reason != ""},
			sql.NullString{String: end.Failure, Valid: end.Failure != ""}, exitCode,
			sql.NullString{String: end.Signal, Valid: end.Signal != ""}, refusals,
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
// record. This boot cannot know whether or how it ended, so the record says lost
// and leaves the time of the end and the refusals unknown.
func (s *Store) RecoverLost(ctx context.Context) error {
	open, err := s.openInEarlierBoots(ctx)
	if err != nil {
		return fmt.Errorf("list lost process runs: %w", err)
	}
	end := End{SubState: SubStateLost, Outcome: OutcomeLost, Reason: ReasonEndUnknown, At: time.Now()}
	return bootrecovery.Each(ctx, "command", open, func(run Run) string {
		return fmt.Sprintf("%s attempt %d", run.Handle, run.Attempt)
	}, func(ctx context.Context, run Run) error {
		_, err := s.writeEnd(ctx, run, end, false)
		return err
	})
}

func (s *Store) openInEarlierBoots(ctx context.Context) ([]Run, error) {
	rows, err := s.database.QueryContext(ctx, `
		SELECT handle, attempt FROM process_runs WHERE incarnation != ? AND outcome IS NULL ORDER BY handle, attempt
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
