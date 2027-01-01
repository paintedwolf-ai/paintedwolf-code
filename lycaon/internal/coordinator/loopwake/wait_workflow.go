package loopwake

import (
	"context"
	"fmt"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watch"
)

// One-second waits support short local readiness checks.
const (
	MinWaitSeconds     = 1
	DefaultWaitSeconds = 60
	MaxWaitSeconds     = 1800
)

// Phase and the pending question come from the same workflow observation.
type waitWorkflow struct {
	phase            string
	pendingUserInput bool
}

func (l *SessionFacts) waitWorkflow(ctx context.Context, sessionID string) (waitWorkflow, error) {
	_, vars, err := l.activeRunAndVarsStrict(ctx, sessionID)
	if err != nil {
		return waitWorkflow{}, fmt.Errorf("read workflow state for wait: %w", err)
	}
	return waitWorkflow{phase: batch.Read(vars).Phase, pendingUserInput: scaffoldvars.HasPendingUserInput(vars)}, nil
}

func (w waitWorkflow) mustPark() bool {
	return w.pendingUserInput || w.phase == batch.PhaseClosed
}

// Before dispatch an idle set can satisfy an explicit all-workers wait.
// It cannot stand in for an actual completion.
func (w waitWorkflow) holdIdle(explicitAll bool) bool {
	return w.phase == batch.PhasePreDispatch && !explicitAll
}

// WaitDeps are what stored waits are evaluated with.
type WaitDeps struct {
	WaitReports workeroutcomes.WaitReports
	Store       *awaitstore.Store
	Watches     *watch.Store
}

// Connect binds the stores that hold and settle waits.
func (l *WaitSubscriptions) Connect(deps WaitDeps) {
	l.waitReports = deps.WaitReports
	l.SetWaitStore(deps.Store)
	if deps.Watches != nil {
		l.SetWatchStore(deps.Watches)
	}
}
