package app

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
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
	guards := questionrelations.GuardFacts{
		WorkerCycle: func(ctx context.Context, tx *sql.Tx, sessionID string) (questionrelations.WorkerCycle, error) {
			return workerCycle(ctx, db.HandleOnTx(database, tx), sessionID)
		},
		ResultCarriesOn:     resultCarriesOn,
		HasPendingUserInput: pendingUserInput,
	}
	return func(tctx tools.ToolContext, reach *recordrelations.Reach, readers *recordrelations.Readers) {
		content := contentFor(tctx)
		questionrelations.BindReaders(readers, func(ctx context.Context, read func(questionrelations.ReaderContext) error) error {
			return db.InReadSnapshot(ctx, database, func(tx *sql.Tx) error {
				return read(questionrelations.ReaderContext{
					Tx:      tx,
					Reach:   *reach,
					Guards:  guards,
					Content: content,
					Clock:   questionrelations.ClockFrom(ctx),
				})
			})
		})
	}
}

// workerCycle applies the rule that wakes the coordinator to the records
// that snapshot holds.
func workerCycle(ctx context.Context, snapshot db.Handle, sessionID string) (questionrelations.WorkerCycle, error) {
	var cycle questionrelations.WorkerCycle
	sess, err := db.New(snapshot).GetSession(ctx, sessionID)
	if err != nil {
		return cycle, fmt.Errorf("read session %s: %w", sessionID, err)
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
		return cycle, fmt.Errorf("%w: %w", questionrelations.ErrGuardUndecided, err)
	}
	if err != nil {
		return cycle, err
	}
	whole := reading.WholeSetWait("")
	cycle.Idle = whole.Satisfied
	if whole.InterruptReason.Interrupts() {
		cycle.Blocked = string(whole.InterruptReason)
	}
	return cycle, nil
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

// userAnswered reports whether the user answered this question of the chat.
func (b *serveBuilder) userAnswered(ctx context.Context, sessionID, questionID string) (bool, error) {
	var rows []recordrelations.UserQuestionsRow
	err := db.InReadSnapshot(ctx, b.storage.Database, func(tx *sql.Tx) error {
		var err error
		rows, err = questionrelations.ReadUserQuestions(ctx, questionrelations.ReaderContext{
			Tx: tx, Reach: recordrelations.Reach{Topology: recordrelations.Topology{SessionID: sessionID}},
		}, recordrelations.Request{Equal: map[string]any{"question_id": questionID}})
		return err
	})
	return err == nil && len(rows) == 1 && rows[0].AnsweredAt != nil, err
}
