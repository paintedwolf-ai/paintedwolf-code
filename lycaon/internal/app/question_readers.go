package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
)

// Bind the questions to the same reach and statement snapshot as other records.
// contentFor reads what a check is about as an invocation finds it now.
func newQuestionReadersBinder(database db.Handle, contentFor func(tools.ToolContext) progress.ContentNow) func(tools.ToolContext, *recordrelations.Reach, *recordrelations.Readers) {
	zone := hostzone.Name()
	guards := questionrelations.GuardFacts{
		WorkerCycleIsIdle: func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
			return workerCycleIsIdle(ctx, db.HandleOnTx(database, tx), sessionID)
		},
		ResultCarriesOn:     resultCarriesOn,
		HasPendingUserInput: pendingUserInput,
	}
	return func(tctx tools.ToolContext, reach *recordrelations.Reach, readers *recordrelations.Readers) {
		content := contentFor(tctx)
		questionrelations.BindReaders(readers, func(ctx context.Context, read func(questionrelations.ReaderContext) error) error {
			return db.InReadSnapshot(ctx, database, func(tx *sql.Tx) error {
				return read(questionrelations.ReaderContext{
					Tx:          tx,
					Reach:       *reach,
					Guards:      guards,
					Content:     content,
					Now:         func() time.Time { return recordrelations.StatementTime(ctx) },
					DefaultZone: zone,
				})
			})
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
			Records:      reader.Records,
			Decisions:    reader.Decisions,
			ApprovalWait: reader.ApprovalWait,
			Readiness:    reader.Readiness,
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
	standings, err := workeroutcomes.ReadResultStandings(ctx, tx, jobIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(standings))
	for jobID, standing := range standings {
		if standing.Kind == workeroutcomes.StandingKnown {
			out[jobID] = standing.Standing.CarriesOn()
		}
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
