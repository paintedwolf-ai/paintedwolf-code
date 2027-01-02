package lifecycle_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// endedBeforeRead ends the run through another request right before read number at.
type endedBeforeRead struct {
	lifecycle.RunReader
	t   *testing.T
	mgr *workflow.RunManager
	at  int
}

func (r *endedBeforeRead) Get(ctx context.Context, runID string) (*api.WorkflowRun, error) {
	r.at--
	if r.at == 0 {
		run, err := r.RunReader.Get(ctx, runID)
		testutil.FailErr(r.t, "read the run", err)
		_, err = r.mgr.Store.Commands.CancelActiveTree(ctx, run, runstate.TreeExit{Reason: "ended elsewhere"})
		testutil.FailErr(r.t, "end the run elsewhere", err)
	}
	return r.RunReader.Get(ctx, runID)
}

// The run a start replaces can end before its turn comes. Whoever named that run
// is told; whoever only asked for a workflow gets it.
func TestStartWhenTheRunItReplacesEndedMeanwhile(t *testing.T) {
	for name, named := range map[string]bool{"the person named the run": true, "the person named no run": false} {
		t.Run(name, func(t *testing.T) {
			mgr, sessionID, _, _ := testWorkflowManager(t)
			first, err := mgr.Starts.StartHuman(t.Context(), sessionID, api.StartWorkflowRunRequest{WorkflowID: "plan", WorkflowVersion: "1.0.1"})
			testutil.FailErr(t, "start the first run", err)

			request := api.StartWorkflowRunRequest{WorkflowID: "options", WorkflowVersion: "1.0.1"}
			between := &endedBeforeRead{RunReader: mgr.Store.Runs, t: t, mgr: mgr, at: 1}
			mgr.Starts.Runs = between
			var second *api.WorkflowRun
			if named {
				between.at = 2
				request.ReplaceRunID, request.ExpectedRevision = first.ID, first.Revision
				second, err = mgr.Starts.Start(hostctx.WithHumanWorkflowStart(t.Context()), sessionID, request)
			} else {
				second, err = mgr.Starts.StartHuman(t.Context(), sessionID, request)
			}
			if between.at > 0 {
				t.Fatal("the first run did not end in between")
			}
			active, readErr := mgr.Store.Runs.ActiveBySession(t.Context(), sessionID)
			testutil.FailErr(t, "read the active run", readErr)
			if named {
				if !errors.Is(err, runstate.ErrRevisionConflict) || active != nil {
					t.Fatalf("start = %v with active run %+v, want a conflict and no run", err, active)
				}
				return
			}
			testutil.FailErr(t, "start the second run", err)
			if active == nil || active.ID != second.ID {
				t.Fatalf("active run = %+v, want %s", active, second.ID)
			}
		})
	}
}
