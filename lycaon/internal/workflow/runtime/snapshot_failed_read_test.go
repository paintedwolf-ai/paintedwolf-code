package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type unreadableChats struct{}

func (unreadableChats) Get(context.Context, string) (*api.Session, error) {
	return nil, errors.New("read failed")
}

func TestSnapshotOfAnUnreadableChatLeavesGatesOpenAndKeepsThePlanPath(t *testing.T) {
	const gate = "topology_stage_complete"
	registry := conditions.NewRegistry()
	noProject := func(ec conditions.EvalContext) (bool, error) { return ec.ProjectDir == "", nil }
	hasProject := func(ec conditions.EvalContext) (bool, error) { return ec.ProjectDir != "", nil }
	testutil.FailErr(t, "register gate", registry.RegisterEventScoped(gate, noProject, hasProject))
	run := &api.WorkflowRun{ID: "run", SessionID: "chat", CurrentPhase: "execute", BlueprintPath: "plans/work.md"}
	manifest := workflowdef.Manifest{Phases: []string{"execute"}, PhaseDefs: []workflowdef.PhaseDef{{ID: "execute", Gates: []string{gate}}}}

	snapshot := (&Snapshots{Sessions: unreadableChats{}, Registry: registry}).Project(t.Context(), run, manifest, nil)

	if snapshot.Blueprint == nil || snapshot.Blueprint.Path != run.BlueprintPath {
		t.Fatalf("plan = %+v, want the path of the run", snapshot.Blueprint)
	}
	if got := snapshot.Phases[0].Gates[0]; got.Satisfied || got.Dormant {
		t.Fatalf("gate = %+v, want it open", got)
	}
}
