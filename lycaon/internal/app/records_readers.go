package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordsReadTxDB interface {
	BeginReadTx(ctx context.Context) (*sql.Tx, error)
}

type recordsScaffoldVarsSource interface {
	ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error)
}

// newHostRecordReadersFactory returns a per-invocation factory that binds the
// computed question, detail, and time relations onto recordrelations.Readers
// using the pinned reach, a read-only SQLite snapshot transaction, and real
// host guard facts (WorkerCycleIsIdle and scaffoldvars.HasPendingUserInput).
func newHostRecordReadersFactory(database recordsReadTxDB, workflows recordsScaffoldVarsSource, results resultrelations.Sources) func(recordrelations.Reach) *recordrelations.Readers {
	if database == nil {
		return nil
	}
	// Every relation reads through this one door to the reader connections.
	snapshot := func(ctx context.Context) (*sql.Tx, func(), error) {
		tx, err := database.BeginReadTx(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("begin records read tx: %w", err)
		}
		return tx, func() { _ = tx.Rollback() }, nil
	}
	results.Snapshot = snapshot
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
			tx, release, err := snapshot(ctx)
			if err != nil {
				return questionrelations.ReaderContext{}, err
			}
			return questionrelations.ReaderContext{
				Tx:      tx,
				Reach:   reach,
				Guards:  guards,
				Now:     time.Now,
				Release: release,
			}, nil
		})
		if results.Tasks != nil {
			resultrelations.Bind(readers, results, reach)
		}
		return readers
	}
}

// resultSources names the services that answer for workers' results.
func (b *serveBuilder) resultSources() resultrelations.Sources {
	return resultrelations.Sources{
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return b.workerRuntime.Tasks.In(tx) },
		Roots: func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
			return worker.TaskRootRefs(ctx, task, b.storage.Projects)
		},
		Promotion: b.sessions.Manager.Promotion,
		Preview:   b.worker.merge.PreviewFindings,
	}
}
