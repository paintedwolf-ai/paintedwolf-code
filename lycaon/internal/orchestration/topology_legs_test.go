package orchestration

import (
	"context"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubRunWorkerStore struct {
	statuses map[string]api.LegStatus
}

func (s stubRunWorkerStore) WorkflowWorkStatuses(context.Context, string) (map[string]api.LegStatus, error) {
	return s.statuses, nil
}

// The plan comes from the topology: bound stages in order, labelled, with the
// status of whichever legs were dispatched and pending for the rest.
func TestRunTopologyLegsProjectsPipelinePlan(t *testing.T) {
	view := TopologyLegView{
		Workers: stubRunWorkerStore{statuses: map[string]api.LegStatus{
			"hunt_correctness": api.LegStatusComplete,
			"hunt_edges":       api.LegStatusRunning,
		}},
		Catalog: extpacks.CatalogForConsumers,
	}
	stagePhases := map[string]string{"hunt_correctness": "hunt", "hunt_edges": "hunt", "hunt_races": "hunt", "triage": "triage"}
	legs, err := view.RunTopologyLegs(context.Background(), &api.WorkflowRun{ID: "run-1"}, "bugbash", stagePhases)
	testutil.FailErr(t, "project bugbash legs", err)
	want := []api.WorkflowTopologyLeg{
		{ID: "hunt_correctness", Stage: "hunt_correctness", PhaseID: "hunt", Label: "Correctness hunt", Status: api.LegStatusComplete},
		{ID: "hunt_edges", Stage: "hunt_edges", PhaseID: "hunt", Label: "Edge case hunt", Status: api.LegStatusRunning},
		{ID: "hunt_races", Stage: "hunt_races", PhaseID: "hunt", Label: "Concurrency hunt", Status: api.LegStatusPending},
		{ID: "triage", Stage: "triage", PhaseID: "triage", Label: "Triage", Status: api.LegStatusPending, WaitsFor: []string{"hunt_correctness", "hunt_edges", "hunt_races"}},
	}
	if diff := cmp.Diff(want, legs); diff != "" {
		t.Fatalf("legs (-want +got):\n%s", diff)
	}
}

func TestPlannedTopologyLegsFanOutSubtasks(t *testing.T) {
	spec := &TopologySpec{FanOut: &FanOutSpec{Subtasks: []string{"Map the area", "Find constraints"}}}
	legs := plannedTopologyLegs(spec, map[string]string{TopologyBindStageFanOut: "fan_out"}, map[string]api.LegStatus{"subtask-1": api.LegStatusRunning})
	want := []api.WorkflowTopologyLeg{
		{ID: "subtask-0", Stage: TopologyBindStageFanOut, PhaseID: "fan_out", Label: "Map the area", Status: api.LegStatusPending},
		{ID: "subtask-1", Stage: TopologyBindStageFanOut, PhaseID: "fan_out", Label: "Find constraints", Status: api.LegStatusRunning},
	}
	if diff := cmp.Diff(want, legs); diff != "" {
		t.Fatalf("legs (-want +got):\n%s", diff)
	}
	if got := plannedTopologyLegs(spec, map[string]string{}, nil); got != nil {
		t.Fatalf("an unbound fan-out projected %+v", got)
	}
}

func TestParseTopologyRequiresPipelineStageLabels(t *testing.T) {
	_, err := ParseTopology([]byte("id: t\npattern: pipeline\npipeline:\n  stages:\n    - name: research\n      profile: repo-researcher\n"))
	if err == nil || !strings.Contains(err.Error(), `pipeline stage "research": label required`) {
		t.Fatalf("err = %v, want label rejection", err)
	}
}

func TestPlannedTopologyLegsPackProbes(t *testing.T) {
	spec := &TopologySpec{Pack: &PackSpec{ProfileID: ProfilePathExplorer, Count: 3}}
	legs := plannedTopologyLegs(
		spec,
		map[string]string{TopologyBindStagePack: "explore"},
		map[string]api.LegStatus{"probe-0": api.LegStatusComplete, "probe-1": api.LegStatusRunning},
	)
	want := []api.WorkflowTopologyLeg{
		{ID: "probe-0", Stage: TopologyBindStagePack, PhaseID: "explore", Label: "path-explorer #1", Status: api.LegStatusComplete},
		{ID: "probe-1", Stage: TopologyBindStagePack, PhaseID: "explore", Label: "path-explorer #2", Status: api.LegStatusRunning},
		{ID: "probe-2", Stage: TopologyBindStagePack, PhaseID: "explore", Label: "path-explorer #3", Status: api.LegStatusPending},
	}
	if diff := cmp.Diff(want, legs); diff != "" {
		t.Fatalf("pack legs (-want +got):\n%s", diff)
	}
	if got := plannedTopologyLegs(spec, map[string]string{}, nil); got != nil {
		t.Fatalf("an unbound pack projected %+v", got)
	}
}

func TestPlannedTopologyLegsSupervisorUnits(t *testing.T) {
	spec := &TopologySpec{Supervisor: &SupervisorSpec{
		ProfileIDs: []string{ProfileCoordinator, ProfileImplementer, ProfileCodeReviewer},
	}}
	legs := plannedTopologyLegs(
		spec,
		map[string]string{"supervisor": "supervise"},
		map[string]api.LegStatus{
			supervisorWorkID:   api.LegStatusComplete,
			ProfileImplementer: api.LegStatusRunning,
		},
	)
	want := []api.WorkflowTopologyLeg{
		{ID: supervisorWorkID, Stage: "supervisor", PhaseID: "supervise", Label: ProfileCoordinator, Status: api.LegStatusComplete},
		{ID: ProfileImplementer, Stage: "supervisor", PhaseID: "supervise", Label: ProfileImplementer, Status: api.LegStatusRunning, WaitsFor: []string{supervisorWorkID}},
		{ID: ProfileCodeReviewer, Stage: "supervisor", PhaseID: "supervise", Label: ProfileCodeReviewer, Status: api.LegStatusPending, WaitsFor: []string{supervisorWorkID}},
	}
	if diff := cmp.Diff(want, legs); diff != "" {
		t.Fatalf("supervisor legs (-want +got):\n%s", diff)
	}
	if got := plannedTopologyLegs(spec, map[string]string{}, nil); got != nil {
		t.Fatalf("an unbound supervisor projected %+v", got)
	}
}
