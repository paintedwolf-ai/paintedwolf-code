package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordsReadTxDB interface {
	BeginReadTx(ctx context.Context) (*sql.Tx, error)
}

// recordSnapshot is what every question relation in one statement reads: one
// state of the database at one time.
type recordSnapshot struct {
	tx  *sql.Tx
	now time.Time
}

func openRecordSnapshot(ctx context.Context, database recordsReadTxDB) (recordSnapshot, func(), error) {
	return recordrelations.Shared(ctx, database, func(ctx context.Context) (recordSnapshot, func(), error) {
		tx, err := database.BeginReadTx(ctx)
		if err != nil {
			return recordSnapshot{}, nil, fmt.Errorf("begin records read tx: %w", err)
		}
		return recordSnapshot{tx: tx, now: time.Now()}, func() { _ = tx.Rollback() }, nil
	})
}

// newQuestionReadersBinder returns the binder that adds the question, detail and
// time relations to an invocation's readers, as its reach allows.
func newQuestionReadersBinder(database recordsReadTxDB, workflows questionrelations.WorkflowFacts) func(recordrelations.Reach, *recordrelations.Readers) {
	zone := hostzone.Name()
	guards := questionrelations.GuardFacts{
		WorkerCycleIsIdle:   workeroutcomes.TxWorkerCycleIsIdle,
		HasPendingUserInput: pendingUserInput,
	}
	return func(reach recordrelations.Reach, readers *recordrelations.Readers) {
		questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
			snapshot, release, err := openRecordSnapshot(ctx, database)
			if err != nil {
				return questionrelations.ReaderContext{}, err
			}
			return questionrelations.ReaderContext{
				Tx:          snapshot.tx,
				Reach:       reach,
				Guards:      guards,
				Workflows:   workflows,
				Now:         func() time.Time { return snapshot.now },
				DefaultZone: zone,
				Release:     release,
			}, nil
		})
	}
}

// workflowFacts reads the runs that the workflow store holds and the definition
// each one follows.
func (b *serveBuilder) workflowFacts() questionrelations.WorkflowFacts {
	facts := questionrelations.WorkflowFacts{Runs: persistence.SessionRunsInTx}
	if b.workflows != nil {
		resolver := b.workflows.Resolver
		facts.Manifest = func(ctx context.Context, tx *sql.Tx, run *api.WorkflowRun) (workflowdef.Manifest, error) {
			return resolver.ForRunWithManifest(ctx, run, func(ctx context.Context, id string) (string, error) {
				return persistence.RunManifestInTx(ctx, tx, id)
			})
		}
	}
	return facts
}

// pendingUserInput reports whether the session's governing run awaits the user.
func pendingUserInput(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	run, vars, err := persistence.ActiveStateInTx(ctx, tx, sessionID)
	if err != nil {
		return false, err
	}
	run, err = workflowruntime.RunUnderMode(ctx, sessionID, run, func(ctx context.Context, id string) (store.RootAuthority, error) {
		return store.EffectiveModeInTx(ctx, tx, id)
	})
	return run != nil && scaffoldvars.HasPendingUserInput(vars), err
}
