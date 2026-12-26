package orchestration

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// unreadWait puts on a run that one of its waits meets failed reads, and takes
// it away once a read works or the wait ends.
type unreadWait struct {
	states WorkflowUnreadWaits
	runID  string
	name   string
	fact   runstate.UnreadFact
	end    func()
}

func (o *OrchestratorImpl) newUnreadWait(runID, name string, fact runstate.UnreadFact) *unreadWait {
	wait := &unreadWait{runID: runID, name: name, fact: fact}
	if o.workflows != nil && runID != "" {
		wait.states = o.workflows.UnreadWaits
	}
	return wait
}

func (w *unreadWait) goesOn(ctx context.Context, err error) {
	if w.end == nil {
		slog.WarnContext(ctx, "Topology run cannot be read; it stays open until it can", "workflow_run_id", w.runID, "wait", w.name, "error", err)
		w.end = func() {}
		if w.states != nil {
			w.end = w.states.Begin(w.runID, w.fact)
		}
	}
	w.show(ctx)
}

func (w *unreadWait) over(ctx context.Context) {
	if w.end != nil {
		slog.InfoContext(ctx, "Topology run no longer waits for a read", "workflow_run_id", w.runID, "wait", w.name)
		w.end()
		w.end = nil
	}
	w.show(context.WithoutCancel(ctx))
}

func (w *unreadWait) show(ctx context.Context) {
	if w.states != nil {
		w.states.Show(ctx, w.runID)
	}
}
