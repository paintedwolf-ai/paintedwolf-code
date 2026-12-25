package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
)

// recordSnapshot is what every question relation in one statement reads: one
// state of the database at one time.
type recordSnapshot struct {
	tx  *sql.Tx
	now time.Time
}

func openRecordSnapshot(ctx context.Context, database db.ReadHandle) (recordSnapshot, func(), error) {
	return recordrelations.Shared(ctx, database, func(ctx context.Context) (recordSnapshot, func(), error) {
		if tx := db.StateRead(ctx, database); tx != nil {
			return recordSnapshot{tx: tx, now: time.Now()}, func() {}, nil
		}
		tx, err := database.BeginReadTx(ctx)
		if err != nil {
			return recordSnapshot{}, nil, fmt.Errorf("begin records read tx: %w", err)
		}
		return recordSnapshot{tx: tx, now: time.Now()}, func() { _ = tx.Rollback() }, nil
	})
}

// newQuestionReadersBinder returns the binder that adds the question, detail and
// time relations to an invocation's readers. Each read sees the approvals that
// the reach has by then.
func newQuestionReadersBinder(database db.ReadHandle) func(*recordrelations.Reach, *recordrelations.Readers) {
	zone := hostzone.Name()
	guards := questionrelations.GuardFacts{
		WorkerCycleIsIdle: func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
			return workerCycleIsIdle(ctx, db.HandleOnTx(database, tx), sessionID)
		},
		ResultCarriesOn:     resultCarriesOn,
		HasPendingUserInput: pendingUserInput,
	}
	return func(reach *recordrelations.Reach, readers *recordrelations.Readers) {
		questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
			snapshot, release, err := openRecordSnapshot(ctx, database)
			if err != nil {
				return questionrelations.ReaderContext{}, err
			}
			return questionrelations.ReaderContext{
				Tx:          snapshot.tx,
				Reach:       *reach,
				Guards:      guards,
				Now:         func() time.Time { return snapshot.now },
				DefaultZone: zone,
				Release:     release,
			}, nil
		})
	}
}

// workerCycleIsIdle applies the rule that wakes the coordinator to the records
// that snapshot holds.
func workerCycleIsIdle(ctx context.Context, snapshot db.Handle, sessionID string) (bool, error) {
	sess, err := db.New(snapshot).GetSession(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("read session %s: %w", sessionID, err)
	}
	tasks := worker.NewTaskReads(snapshot)
	reader := workerops.NewReader(workerrecords.New(snapshot), tasks, decisions.NewSQL(snapshot), nil, nil)
	reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
		ProjectID:            sess.ProjectID,
		CoordinatorSessionID: sessionID,
		WorkerEnabled:        true,
		Ledger:               tasks,
		Facts: workeroutcomes.WorkerFactsPort{
			Records:   reader.Records,
			Decisions: reader.Decisions,
			Readiness: workeroutcomes.WorkerReadiness(reader.Readiness),
		},
	})
	if unknown, ok := workeroutcomes.IsReadUnknown(err); ok && unknown.Kind == workeroutcomes.ReadUnknownRecoveryRequired {
		return false, fmt.Errorf("%w: %w", questionrelations.ErrGuardUndecided, err)
	}
	if err != nil {
		return false, err
	}
	return reading.WholeSetWait("").Satisfied, nil
}

// resultCarriesOn reports of each finished job whether its worker works on by
// itself, from the derivation that decides the coordinator's own wake. A job
// whose records cannot say is left out.
func resultCarriesOn(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]bool, error) {
	standings, err := workeroutcomes.ResultStandings(ctx, tx, jobIDs)
	if err != nil && !errors.Is(err, workeroutcomes.ErrResultStandingUnknown) {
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
