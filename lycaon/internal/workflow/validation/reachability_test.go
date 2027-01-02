package validation

import (
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestValidatePhaseReachabilityDanglingChildNext(t *testing.T) {
	m := workflowdef.Manifest{
		ID:      "dangling-child-next",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "start", Next: "done", ChildNext: "missing_child"},
			{ID: "done", Terminal: true},
		},
	}
	diags := ValidatePhaseReachability(m)
	count := 0
	for _, d := range diags {
		if d.Code == "phase_dangling_next" && d.Field == "phases[start].child_next" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 phase_dangling_next on phases[start].child_next, got %d (%+v)", count, diags)
	}
}

func TestValidatePhaseReachabilityChildNextCycle(t *testing.T) {
	m := workflowdef.Manifest{
		ID:      "child-next-cycle",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "start", Next: "done", ChildNext: "child_a"},
			{ID: "child_a", Next: "child_b"},
			{ID: "child_b", Next: "child_a"},
			{ID: "done", Terminal: true},
		},
	}
	diags := ValidatePhaseReachability(m)
	count := 0
	for _, d := range diags {
		if d.Code == "phase_cycle" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected 1 phase_cycle for next-loop starting at child_next, got %d (%+v)", count, diags)
	}
}

func TestValidatePhaseReachabilityAcceptsValidChildNextExit(t *testing.T) {
	m := workflowdef.Manifest{
		ID:      "valid-worker-child-exit",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "start", Next: "done", ChildNext: "child_work"},
			{ID: "child_work", Next: "child_loop", ChildNext: "done"},
			{ID: "child_loop", Next: "child_work"},
			{ID: "done", Terminal: true},
		},
	}
	diags := ValidatePhaseReachability(m)
	for _, d := range diags {
		if d.Code == "phase_cycle" {
			t.Fatalf("valid child_next exit falsely flagged as phase_cycle: %+v", diags)
		}
	}
}
