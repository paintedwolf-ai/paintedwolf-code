package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
	workers := seedStageWorkers(t, mgr, run.ID, "hunt_edges")
	reads := &unreadableVars{VarsReader: mgr.Store.Runs}
	mgr.Phases.Vars = runstate.NewVariables(reads, mgr.Store.State, sessions.Sessions)
	workers := seedStageWorkers(t, mgr, run.ID, "hunt_edges")
	unread := errors.New("store cannot be read")
	for _, failing := range []unreadableVars{{run: unread}, {vars: unread}} {
		reads.run, reads.vars = failing.run, failing.vars
		var notWritten *runstate.NotWrittenError
		if err := mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"hunt_edges": ""}, workers, ""); !errors.As(err, &notWritten) || recorded() {
			t.Fatalf("stage of an unread run = %v, recorded %v", err, recorded())
		}
	}
	reads.run, reads.vars = nil, nil
	testutil.FailErr(t, "record the stage", mgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"hunt_edges": ""}, workers, ""))
	if !recorded() {
		t.Fatal("stage was not recorded once the reads worked")
	}
}
