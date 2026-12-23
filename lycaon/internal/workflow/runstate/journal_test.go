package runstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowLifecycleGroupsPreserveAdmissionAndRecovery(t *testing.T) {
	declared := api.AllWorkflowRunStatusValues()
	if len(declared) == 0 {
		t.Fatal("no workflow run statuses")
	}
	for _, status := range declared {
		if status.IsActive() == status.IsTerminal() {
			t.Errorf("status %q must either hold or release the active slot", status)
		}
		if status.IsControllable() && !status.IsActive() {
			t.Errorf("inactive status %q admits workflow controls", status)
		}
		if status.IsPurgeable() && !status.IsTerminal() {
			t.Errorf("unfinished status %q allows receipt removal", status)
		}
	}
	if failed := api.WorkflowRunStatusFailed; !failed.IsTerminal() || failed.IsPurgeable() {
		t.Error("failure must release the slot and retain evidence")
	}
	if waiting := api.WorkflowRunStatusPausedOnChild; !waiting.IsActive() || waiting.IsControllable() {
		t.Error("a run waiting on a child must hold its slot without admitting controls")
	}
	unknown := api.WorkflowRunStatus("__unknown__")
	if unknown.IsActive() || unknown.IsTerminal() || unknown.IsControllable() || unknown.IsPurgeable() {
		t.Error("an unknown status acquired lifecycle permissions")
	}
}

func TestNewBoundaryMessageUsesSystemRole(t *testing.T) {
	run := &api.WorkflowRun{ID: "run", SessionID: "session", WorkflowID: "plan", WorkflowVersion: "1.0.0"}
	msg := runstate.NewBoundaryMessage(run, "started", "research", "user request")
	if msg.Role != api.MessageRoleSystem || msg.Kind != api.MessageKindWorkflowBoundary || msg.WorkflowRunID != "run" || msg.ID == "" {
		t.Fatalf("boundary row = %+v", msg)
	}
	want := api.WorkflowBoundaryMeta{Event: "started", WorkflowID: "plan", WorkflowVersion: "1.0.0", Phase: "research", Reason: "user request"}
	if msg.WorkflowBoundary == nil || *msg.WorkflowBoundary != want {
		t.Fatalf("boundary meta = %+v want %+v", msg.WorkflowBoundary, want)
	}
}
