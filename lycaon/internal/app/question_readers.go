package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
)

type recordsReadTxDB interface {
	BeginReadTx(ctx context.Context) (*sql.Tx, error)
}

// recordSnapshot is what every question and command relation in one statement
// reads: one state of the database and the running commands at one time.
type recordSnapshot struct {
	commands processruns.Moment
	now      time.Time
}

func openRecordSnapshot(ctx context.Context, database recordsReadTxDB, jobs *bgprocess.Registry) (recordSnapshot, func(), error) {
	return recordrelations.Shared(ctx, database, func(ctx context.Context) (recordSnapshot, func(), error) {
		return beginRecordSnapshot(ctx, database, jobs)
	})
}

// beginRecordSnapshot reads the state of now. jobs is nil in a host that runs no
// commands.
func beginRecordSnapshot(ctx context.Context, database recordsReadTxDB, jobs *bgprocess.Registry) (recordSnapshot, func(), error) {
	begin := func() (*sql.Tx, error) { return database.BeginReadTx(ctx) }
	var (
		at  processruns.Moment
		err error
	)
	if jobs == nil {
		at.Tx, err = begin()
	} else {
		at, err = jobs.Moment(ctx, begin)
	}
	if err != nil {
		return recordSnapshot{}, nil, fmt.Errorf("begin records read tx: %w", err)
	}
	return recordSnapshot{commands: at, now: time.Now()}, func() { _ = at.Tx.Rollback() }, nil
}

// newQuestionReadersBinder returns the binder that adds the question, detail and
// time relations to an invocation's readers, as its reach allows.
func newQuestionReadersBinder(database recordsReadTxDB, jobs func() *bgprocess.Registry) func(recordrelations.Reach, *recordrelations.Readers) {
	zone := hostzone.Name()
	guards := questionrelations.GuardFacts{
		WorkerCycleIsIdle:   workeroutcomes.TxWorkerCycleIsIdle,
		ResultCarriesOn:     resultCarriesOn,
		HasPendingUserInput: pendingUserInput,
	}
	return func(reach recordrelations.Reach, readers *recordrelations.Readers) {
		questionrelations.BindReaders(readers, func(ctx context.Context) (questionrelations.ReaderContext, error) {
			snapshot, release, err := openRecordSnapshot(ctx, database, jobs())
			if err != nil {
				return questionrelations.ReaderContext{}, err
			}
			return questionrelations.ReaderContext{
				Tx:          snapshot.commands.Tx,
				Reach:       reach,
				Guards:      guards,
				Commands:    snapshot.commands.Live,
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
