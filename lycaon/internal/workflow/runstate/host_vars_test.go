package runstate_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/scaffoldvars"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// The approval is asked for from the moment the run enters its phase, and each
// later entry asks afresh whatever was approved before.
func TestHumanApprovalIsAskedForAtPhaseEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vars := runstate.StampHumanApprovalPhase(map[string]any{}, &workflowdef.HumanApprovalConfig{}, "blueprints/plan.md")
		opened, ok := scaffoldvars.HumanApprovalAwaitingSince(vars)
		if !ok {
			t.Fatal("no stamp when the approval phase was entered")
		}

		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		vars = runstate.SetHumanApprovalIssued(vars, true)
		vars = runstate.SetHumanApprovalHash(vars, "sha256:approved")
		if kept, ok := scaffoldvars.HumanApprovalAwaitingSince(vars); !ok || !kept.Equal(opened) {
			t.Fatalf("recording the approval moved its stamp: %v -> %v", opened, kept)
		}

		vars = runstate.StampHumanApprovalPhase(vars, &workflowdef.HumanApprovalConfig{}, "blueprints/plan.md")
		reopened, ok := scaffoldvars.HumanApprovalAwaitingSince(vars)
		if !ok || !reopened.After(opened) {
			t.Fatalf("entering again stamped %v, want after %v", reopened, opened)
		}
		if hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash"); ok && hash != "" {
			t.Fatalf("entering again kept the approved content %q", hash)
		}
	})
}

// A phase's feedback or decision request ages from when the phase asked.
func TestPendingInputSinceIsTheRequestTime(t *testing.T) {
	before := time.Now().UTC()
	vars := runstate.SetFeedbackPending(map[string]any{}, "review", "Approve this?")
	since, ok := runstate.PendingInputSince(vars)
	if !ok || since.Before(before) || since.After(time.Now().UTC()) {
		t.Fatalf("feedback since = %v (ok=%v), want the request time", since, ok)
	}

	before = time.Now().UTC()
	vars = runstate.SetDecisionPending(map[string]any{}, "choose", "Which?", []string{"a", "b"})
	since, ok = runstate.PendingInputSince(vars)
	if !ok || since.Before(before) || since.After(time.Now().UTC()) {
		t.Fatalf("decision since = %v (ok=%v), want the request time", since, ok)
	}
}
