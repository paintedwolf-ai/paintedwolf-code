package phases

import (
	"context"
	"database/sql"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Exit is a decided way out of a run's phase. It holds the run's variables until
// Release, so that what was decided is still true when it is committed.
//
// What follows the commit may be lost with the host. The commit records the
// entry that is still owed, and recovery of open runs picks it up.
type Exit struct {
	// Run is the run as the exit leaves it.
	Run *api.WorkflowRun
	// From is the phase that the run was in.
	From string
	// AlreadyAdvanced means that the host left the phase before the coordinator
	// asked, and the exit only takes note of it.
	AlreadyAdvanced bool

	commands runstate.CommandReceipts
	mutation runstate.CommandMutation
	entryID  int64
	release  func()
	follow   func(context.Context) (*api.WorkflowRun, int64, error)
	converge func(context.Context, *api.WorkflowRun) (*api.WorkflowRun, int64, error)
}

func (m *Service) newExit(
	ctx context.Context, run *api.WorkflowRun, from string, command runstate.CommandMeta, vars map[string]any, messages []api.Message,
	posture api.SessionPosture, workers runstate.WorkerMutation, entryID int64, follow func(context.Context) (*api.WorkflowRun, int64, error),
) (*Exit, error) {
	mutation, err := m.Journal.Mutation(ctx, run, command.Kind, command.Payload, runstate.CommandMutation{
		Vars: vars, Messages: messages, Posture: posture, Workers: workers,
	})
	if err != nil {
		return nil, err
	}
	return &Exit{Run: run, From: from, commands: m.Journal.Commands, mutation: mutation, entryID: entryID, follow: follow, converge: keepRun}, nil
}

func keepRun(_ context.Context, run *api.WorkflowRun) (*api.WorkflowRun, int64, error) {
	return run, 0, nil
}

// convergeAfter lets the run pass the entered phases whose gates are met already.
func (e *Exit) convergeAfter(m *Service, manifest workflowdef.Manifest) {
	e.converge = func(ctx context.Context, run *api.WorkflowRun) (*api.WorkflowRun, int64, error) {
		return m.convergeEnteredPhases(ctx, run, manifest, AdvanceOptions{})
	}
}

// Commit commits the exit in a transaction of its own.
func (e *Exit) Commit(ctx context.Context) error {
	return e.commands.CommitCommand(ctx, e.Run, e.mutation)
}

// CommitTx commits the exit in the caller's transaction. The caller calls
// Announce and FollowUp once that has committed.
func (e *Exit) CommitTx(ctx context.Context, tx *sql.Tx) error {
	return e.commands.CommitCommandTx(ctx, tx, e.Run, e.mutation)
}

// Announce delivers the events that CommitTx wrote.
func (e *Exit) Announce() { e.commands.Announce() }

// Release unlocks the run's variables. It may be called more than once.
func (e *Exit) Release() {
	if e.release != nil {
		e.release()
		e.release = nil
	}
}

// FollowUp does what follows from the committed exit: it starts what the entered
// phase begins with and wakes who waits for it. The caller has released the exit.
func (e *Exit) FollowUp(ctx context.Context) (*api.WorkflowRun, error) {
	run, _, err := e.followUp(ctx)
	return run, err
}

func (e *Exit) followUp(ctx context.Context) (*api.WorkflowRun, int64, error) {
	ctx = runstate.FollowUpContext(ctx)
	run, entryID, err := e.follow(ctx)
	if err != nil {
		return nil, 0, err
	}
	converged, convergedEntryID, err := e.converge(ctx, run)
	if err != nil {
		return nil, 0, err
	}
	if convergedEntryID > 0 {
		entryID = convergedEntryID
	}
	return converged, entryID, nil
}

// take commits the exit and does what follows.
func (e *Exit) take(ctx context.Context) (*api.WorkflowRun, error) {
	defer e.Release()
	if err := e.Commit(ctx); err != nil {
		return nil, err
	}
	e.Release()
	return e.FollowUp(ctx)
}
