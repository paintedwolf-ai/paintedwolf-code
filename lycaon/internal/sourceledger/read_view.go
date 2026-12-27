package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// ReadView binds History, Comparisons, and Git to one SQLite read snapshot so
// every query in a multi-step read observes the same ledger state without
// opening a second connection.
type ReadView struct {
	History     *History
	Comparisons *Comparisons
	Git         *Git
	tx          *sql.Tx
}

// Close releases the underlying read snapshot transaction.
func (v *ReadView) Close() error {
	if v == nil || v.tx == nil {
		return nil
	}
	tx := v.tx
	v.tx = nil
	return tx.Rollback()
}

// OpenReadView starts one read snapshot transaction spanning History,
// Comparisons, and Git.
func (s *Store) OpenReadView(ctx context.Context) (*ReadView, error) {
	if s == nil {
		return nil, fmt.Errorf("ledger not configured")
	}
	return s.History.OpenReadView(ctx)
}

// OpenReadView starts one read snapshot transaction spanning History,
// Comparisons, and Git. Calling OpenReadView on a History already bound to a
// ReadView reuses its snapshot without opening another connection.
func (s *History) OpenReadView(ctx context.Context) (*ReadView, error) {
	if s == nil {
		return nil, fmt.Errorf("ledger not configured")
	}
	if s.readTx != nil {
		return &ReadView{
			History:     s,
			Comparisons: s.viewComparisons,
			Git:         s.viewGit,
		}, nil
	}
	if s.sqlDB == nil {
		return nil, fmt.Errorf("ledger not configured")
	}
	tx, err := db.BeginReadSnapshot(ctx, s.sqlDB)
	if err != nil {
		return nil, err
	}
	// Pin the SQLite WAL read snapshot immediately rather than waiting for the
	// first table read on a deferred transaction.
	var pinned int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects LIMIT 1`).Scan(&pinned); err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, err
	}
	hist := s.withReadTx(tx)
	return &ReadView{
		History:     hist,
		Comparisons: hist.viewComparisons,
		Git:         hist.viewGit,
		tx:          tx,
	}, nil
}

func (s *History) withReadTx(tx *sql.Tx) *History {
	cp := *s
	cp.queries = s.queries.WithTx(tx)
	cp.sqlDB = nil
	cp.readTx = tx
	cp.commands = nil
	cp.walk = nil
	if s.viewRetention != nil {
		ret := s.viewRetention.withReadTx(tx)
		cp.viewRetention = ret
		cp.retention = ret
	}
	if s.viewComparisons != nil {
		cmp := s.viewComparisons.withReadTx(tx)
		cp.viewComparisons = cmp
		cp.comparisons = cmp
	} else if s.comparisons != nil {
		cp.comparisons = s.comparisons.withTx(tx)
	}
	if s.viewGit != nil {
		git := s.viewGit.withReadTx(tx)
		cp.viewGit = git
		cp.git = git
	}
	return &cp
}

func (s *History) readSnapshot(ctx context.Context) (*sql.Tx, func(), error) {
	if s == nil {
		return nil, nil, fmt.Errorf("ledger not configured")
	}
	if s.readTx != nil {
		return s.readTx, func() {}, nil
	}
	if s.sqlDB == nil {
		return nil, nil, fmt.Errorf("ledger not configured")
	}
	tx, err := db.BeginReadSnapshot(ctx, s.sqlDB)
	if err != nil {
		return nil, nil, err
	}
	return tx, func() { _ = tx.Rollback() }, nil
}

func (s *Git) withReadTx(tx *sql.Tx) *Git {
	if s == nil || tx == nil {
		return s
	}
	return &Git{queries: s.queries.WithTx(tx)}
}
