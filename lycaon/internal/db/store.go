package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const storeCloseTimeout = 30 * time.Second

// StoreShutdownFloor is the time the clean marker and the WAL truncate are
// guaranteed, whatever the caller's remaining budget. Skipping them costs the
// next boot a background whole-store audit, so an already-spent shutdown
// context must not be what decides they run.
const StoreShutdownFloor = 3 * time.Second

// Handle is the durable-store interface used by repositories.
type Handle interface {
	DBTX
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	Close() error
}

// ReadHandle adds consistent read snapshots.
type ReadHandle interface {
	Handle
	BeginReadTx(context.Context) (*sql.Tx, error)
}

// Store manages a serialized writer and concurrent readers.
type Store struct {
	audit   auditControl
	health  storeHealth
	dataDir string
	writer  *sql.DB
	reader  *sql.DB

	closeOnce       sync.Once
	closeErr        error
	truncatePending atomic.Bool
	writeCount      atomic.Uint64
	writes          writeWatch
	maintenance     chan struct{}
	checkpoint      chan struct{}
	// maintenanceState is in-memory progress; a restart begins its counters anew.
	maintenanceState maintenanceState
	// integrityAuditDue covers unclean shutdowns and unfinished audits.
	integrityAuditDue bool
}

func newStore(writer, reader *sql.DB) *Store {
	s := &Store{
		health: storeHealth{failed: make(chan struct{})},
		writer: writer, reader: reader,
		maintenance: make(chan struct{}, 1), checkpoint: make(chan struct{}, 1),
	}
	s.signalMaintenance()
	s.signalCheckpoint()
	return s
}

// ExecContext runs on the writer.
func (s *Store) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if err := s.Failure(); err != nil {
		return nil, err
	}
	if s == nil || s.writer == nil {
		return nil, errors.New("execute durable store: writer is closed")
	}
	result, err := s.writer.ExecContext(ctx, query, args...)
	if err == nil {
		s.noteWrite()
	}
	return result, err
}

// PrepareContext uses the writer because statement access mode is unknown.
func (s *Store) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if err := s.Failure(); err != nil {
		return nil, err
	}
	if s == nil || s.writer == nil {
		return nil, errors.New("prepare durable store: writer is closed")
	}
	return s.writer.PrepareContext(ctx, query)
}

// QueryContext runs on the read-only pool, reusing any active ReadScope
// snapshot pinned to ctx so statement-wide reads never acquire a second
// connection from the reader pool.
func (s *Store) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if s == nil || s.reader == nil {
		return nil, errors.New("query durable store: reader is closed")
	}
	if scope := readScopeFrom(ctx); scope != nil {
		tx, owned, err := scope.pin(ctx, s)
		if err != nil {
			return nil, err
		}
		if tx != nil && !owned {
			return tx.QueryContext(ctx, query, args...)
		}
		if owned && tx != nil {
			_ = tx.Rollback()
		}
	}
	return s.reader.QueryContext(ctx, query, args...)
}

// QueryRowContext runs on the read-only pool, reusing any active ReadScope
// snapshot pinned to ctx. A snapshot pin failure is propagated through the
// returned Row rather than falling through to an independent reader query.
func (s *Store) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if s == nil || s.reader == nil {
		panic("query durable store: nil reader")
	}
	if scope := readScopeFrom(ctx); scope != nil {
		tx, owned, err := scope.pin(ctx, s)
		if err != nil {
			failedCtx, cancel := context.WithCancelCause(ctx)
			cancel(err)
			return s.reader.QueryRowContext(failedCtx, query, args...)
		}
		if tx != nil && !owned {
			return tx.QueryRowContext(ctx, query, args...)
		}
		if owned && tx != nil {
			_ = tx.Rollback()
		}
	}
	return s.reader.QueryRowContext(ctx, query, args...)
}

// BeginTx starts an immediate writer transaction.
func (s *Store) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if err := s.Failure(); err != nil {
		return nil, err
	}
	if s == nil || s.writer == nil {
		return nil, errors.New("begin durable transaction: writer is closed")
	}
	tx, err := s.writer.BeginTx(ctx, opts)
	if err == nil {
		if failure := s.Failure(); failure != nil {
			_ = tx.Rollback()
			return nil, failure
		}
		s.noteWrite()
	}
	return tx, err
}

// BeginReadTx takes a consistent snapshot of what is committed now on the
// concurrent reader pool.
func (s *Store) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	if s == nil || s.reader == nil {
		return nil, errors.New("begin durable read transaction: reader is closed")
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	// SQLite takes the snapshot at the first read, not at BEGIN.
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM sqlite_schema LIMIT 1)`).Scan(&tables); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("take durable read snapshot: %w", err)
	}
	return tx, nil
}

// BeginReadSnapshot starts a consistent read, on the reader pool of a handle that
// has one. There it waits for no write, holds none back, and outlives a failed writer.
func BeginReadSnapshot(ctx context.Context, database Handle) (*sql.Tx, error) {
	if reader, ok := database.(ReadHandle); ok {
		return reader.BeginReadTx(ctx)
	}
	return database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

const (
	maintenanceWriteStride = 512
	// Maintenance takes its turn once the writer has been quiet this long,
	// and yields to continuous writes for at most maintenanceTurnMaxYield.
	maintenanceQuietPeriod  = 100 * time.Millisecond
	maintenanceTurnMaxYield = 10 * maintenanceQuietPeriod
)

func (s *Store) noteWrite() {
	s.writes.notify()
	if s.writeCount.Add(1)%maintenanceWriteStride == 0 {
		s.signalMaintenance()
		s.signalCheckpoint()
	}
}

func (s *Store) signalMaintenance() {
	select {
	case s.maintenance <- struct{}{}:
	default:
	}
}

func (s *Store) maintenanceSignals() <-chan struct{} { return s.maintenance }

func (s *Store) signalCheckpoint() {
	select {
	case s.checkpoint <- struct{}{}:
	default:
	}
}

func (s *Store) checkpointSignals() <-chan struct{} { return s.checkpoint }

// Close drains the store with a bounded background context.
func (s *Store) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), storeCloseTimeout)
	defer cancel()
	return s.Shutdown(ctx)
}

// shutdownContext keeps the caller's deadline when it still leaves room for the
// final marker and truncate, and otherwise falls back to the floor.
func shutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent.Err() == nil {
		if deadline, ok := parent.Deadline(); !ok || time.Until(deadline) >= StoreShutdownFloor {
			return context.WithCancel(parent)
		}
	}
	return context.WithTimeout(context.WithoutCancel(parent), StoreShutdownFloor)
}

// Shutdown closes readers, truncates the WAL, and closes the writer once.
func (s *Store) Shutdown(parent context.Context) error {
	if s == nil {
		return nil
	}
	ctx, cancel := shutdownContext(parent)
	defer cancel()
	s.closeOnce.Do(func() {
		var errs []error
		if s.reader != nil {
			if err := s.reader.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close durable readers: %w", err))
			}
		}
		if s.writer != nil && s.Failure() != nil {
			errs = append(errs, s.writer.Close())
		} else if s.writer != nil {
			// Include the clean marker in the final checkpoint.
			markErr := markShutdownState(ctx, s.writer, true)
			if markErr != nil {
				errs = append(errs, fmt.Errorf("mark clean shutdown: %w", markErr))
			}
			result, err := checkpointDatabase(ctx, s.writer, WALCheckpointTruncate)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("truncate durable wal: %w", err))
			case !result.Complete():
				errs = append(errs, fmt.Errorf(
					"truncate durable wal: busy=%v log_frames=%d checkpointed_frames=%d",
					result.Busy, result.LogFrames, result.CheckpointedFrames,
				))
			}
			if err := s.writer.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close durable writer: %w", err))
			}
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

func (s *Store) writerDB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.writer
}

// StoreStats reports the writer and reader pools separately.
type StoreStats struct {
	Writer sql.DBStats
	Reader sql.DBStats
}

// Stats returns a point-in-time view of both pools.
func (s *Store) Stats() StoreStats {
	if s == nil {
		return StoreStats{}
	}
	var out StoreStats
	if s.writer != nil {
		out.Writer = s.writer.Stats()
	}
	if s.reader != nil {
		out.Reader = s.reader.Stats()
	}
	return out
}

// DataDir is the directory the store was opened in, as configured. It is empty for a store in memory.
func (s *Store) DataDir() string { return s.dataDir }

// DataDir reports the data directory of a handle that names one, and is empty for any other.
// SQLite is not asked: it reports the resolved path, which can differ from the configured one.
func DataDir(database DBTX) string {
	if located, ok := database.(interface{ DataDir() string }); ok {
		return located.DataDir()
	}
	return ""
}
