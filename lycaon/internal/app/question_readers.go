package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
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
func newQuestionReadersBinder(database recordsReadTxDB, boundary *sandbox.Boundary) func(tools.ToolContext, recordrelations.Reach, *recordrelations.Readers) {
	zone := hostzone.Name()
	guards := questionrelations.GuardFacts{
		WorkerCycleIsIdle:   workeroutcomes.TxWorkerCycleIsIdle,
		ResultCarriesOn:     resultCarriesOn,
		HasPendingUserInput: pendingUserInput,
	}
	return func(tctx tools.ToolContext, reach recordrelations.Reach, readers *recordrelations.Readers) {
		content := checkContent(boundary, tctx)
		questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
			snapshot, release, err := openRecordSnapshot(ctx, database)
			if err != nil {
				return questionrelations.ReaderContext{}, err
			}
			return questionrelations.ReaderContext{
				Tx:          snapshot.tx,
				Reach:       reach,
				Guards:      guards,
				Content:     content,
				Now:         func() time.Time { return snapshot.now },
				DefaultZone: zone,
				Release:     release,
			}, nil
		})
	}
}

// resultCarriesOn reports of each finished job whether its worker works on by
// itself, from the derivation that decides the coordinator's own wake.
func resultCarriesOn(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]bool, error) {
	standings, err := workeroutcomes.ResultStandings(ctx, tx, jobIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(standings))
	for jobID, standing := range standings {
		out[jobID] = standing.CarriesOn()
	}
	return out, nil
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
