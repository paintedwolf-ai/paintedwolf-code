package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadableVars fails the reads it is given an error for.
type unreadableVars struct {
	runstate.VarsReader
	run, vars error
}

func (r *unreadableVars) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if r.run != nil {
		return nil, r.run
	}
	return r.VarsReader.Get(ctx, id)
}

func (r *unreadableVars) GetScaffoldVars(ctx context.Context, id string) (map[string]any, error) {
	if r.vars != nil {
		return nil, r.vars
	}
	return r.VarsReader.GetScaffoldVars(ctx, id)
}

// A stage whose run could not be read is known not to be recorded, so it can be
// recorded once the reads work.
func TestAStageOfAnUnreadRunIsNotRecorded(t *testing.T) {
	mgr, sessions, _, _ := testManager(t)
	run, err := startRun(t.Context(), mgr, "sess-1", "bugbash", "1.1.1")
	testutil.FailErr(t, "start run", err)
	recorded := func() bool {
		vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "read recorded stages", err)
		stages, _ := vars["topology_stages"].(map[string]any)
		return stages["hunt_edges"] != nil
	}
	reads := &unreadableVars{VarsReader: mgr.Store.Runs}
	mgr.Phases.Vars = runstate.NewVariables(reads, mgr.Store.State, sessions.Sessions)
	unread := errors.New("store cannot be read")
	for _, failing := range []unreadableVars{{run: unread}, {vars: unread}} {
		reads.run, reads.vars = failing.run, failing.vars
		var notWritten *runstate.NotWrittenError
		if err := mgr.Phases.MarkTopologyStageComplete(t.Context(), run.ID, "hunt_edges", "", ""); !errors.As(err, &notWritten) || recorded() {
			t.Fatalf("stage of an unread run = %v, recorded %v", err, recorded())
		}
	}
	reads.run, reads.vars = nil, nil
	testutil.FailErr(t, "record the stage", mgr.Phases.MarkTopologyStageComplete(t.Context(), run.ID, "hunt_edges", "", ""))
	if !recorded() {
		t.Fatal("stage was not recorded once the reads worked")
	}
}

type unreadGate struct {
	workflowgates.GateEvaluator
	err error
}

func (g *unreadGate) PhaseGateMet(ctx context.Context, manifest workflowdef.Manifest, run *api.WorkflowRun, vars map[string]any) (bool, workflowgates.GateCheckResult, error) {
	if g.err != nil {
		return false, workflowgates.GateCheckResult{}, g.err
	}
	return g.GateEvaluator.PhaseGateMet(ctx, manifest, run, vars)
}

// A finished stage whose phase could not be judged is asked for again, and
// asking again stores the stage no second time.
func TestAStageAsksAgainUntilItsPhaseIsJudged(t *testing.T) {
	mgr, _, _, _ := testManager(t)
	run, err := startRun(t.Context(), mgr, "sess-1", "bugbash", "1.1.1")
	testutil.FailErr(t, "start run", err)
	gate := &unreadGate{GateEvaluator: mgr.Phases.Gates, err: errors.New("store cannot be read")}
	mgr.Phases.Gates = gate
	mark := func() error {
		return mgr.Phases.MarkTopologyStageComplete(t.Context(), run.ID, "hunt_edges", "found", "")
	}
	revision := int64(0)
	for ask := range 3 {
		var notWritten *runstate.NotWrittenError
		if err := mark(); !errors.As(err, &notWritten) || !errors.Is(err, gate.err) {
			t.Fatalf("stage of an unjudged phase = %v", err)
		}
		current, err := mgr.Store.Runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "read run", err)
		if ask > 0 && current.Revision != revision {
			t.Fatalf("asking again stored the stage again: revision %d, then %d", revision, current.Revision)
		}
		revision = current.Revision
	}
	gate.err = nil
	testutil.FailErr(t, "judge the phase", mark())
}
