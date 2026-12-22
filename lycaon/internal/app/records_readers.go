package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

type recordsReadTxDB interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

type recordsScaffoldVarsSource interface {
	ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error)
}

// newHostRecordReadersFactory returns a per-invocation factory that binds the
// computed question, detail, and time relations onto recordrelations.Readers
// using the pinned reach, a read-only SQLite snapshot transaction, and real
// host guard facts (WorkerCycleIsIdle and scaffoldvars.HasPendingUserInput).
func newHostRecordReadersFactory(database recordsReadTxDB, workflows recordsScaffoldVarsSource) func(recordrelations.Reach) *recordrelations.Readers {
	if database == nil {
		return nil
	}
	return func(reach recordrelations.Reach) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		guards := questionrelations.GuardFacts{
			WorkerCycleIsIdle: workeroutcomes.TxWorkerCycleIsIdle,
		}
		if workflows != nil {
			guards.HasPendingUserInput = func(ctx context.Context, sessionID string) (bool, error) {
				vars, err := workflows.ScaffoldVarsForSession(ctx, sessionID)
				if err != nil {
					return false, err
				}
				return scaffoldvars.HasPendingUserInput(vars), nil
			}
		}
		questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
			tx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return questionrelations.ReaderContext{}, fmt.Errorf("begin records read tx: %w", err)
			}
			return questionrelations.ReaderContext{
				Tx:      tx,
				Reach:   reach,
				Guards:  guards,
				Now:     time.Now,
				Release: func() { _ = tx.Rollback() },
			}, nil
		})
		return readers
	}
}
