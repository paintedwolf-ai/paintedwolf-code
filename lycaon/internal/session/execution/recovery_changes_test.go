package execution

import (
	"context"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestALostResultLeavesItsFileChangesOpen(t *testing.T) {
	writes := map[toolcontract.Lifecycle]bool{
		toolcontract.LifecycleReadOnly: false, toolcontract.LifecycleDBTransaction: false, toolcontract.LifecycleEphemeralControl: false,
		toolcontract.LifecycleJournaledMutation: true, toolcontract.LifecycleDurableJob: true, toolcontract.LifecycleEffectAttempt: true,
	}
	settled := []api.InvocationStatus{
		api.InvocationStatusCompleted, api.InvocationStatusInterrupted, api.InvocationStatusRejected, api.InvocationStatusError,
	}
	for lifecycle, canWrite := range writes {
		for _, status := range settled {
			for _, ran := range []struct {
				name    string
				invoked *bool
				open    bool
			}{{"ran", new(true), true}, {"did not run", new(false), false}, {"not known", nil, true}} {
				want := canWrite && ran.open
				rec := api.InvocationReceipt{Lifecycle: lifecycle.String(), Status: status, Invoked: ran.invoked}
				if got := changesUnknown(rec); got != want {
					t.Errorf("%s call, %s, %s: changes unknown = %t, want %t", lifecycle, status, ran.name, got, want)
				}
			}
		}
	}
}

type savedChanges struct{ CallRecords }

func (savedChanges) InterruptedChanges(_ context.Context, tool, _, _ string) (*toolrejection.ToolReject, error) {
	return &toolrejection.ToolReject{Code: policycode.ToolOwnerInterrupted, Data: map[string]any{"tool": tool, "changes_saved": int64(2)}}, nil
}

func TestSavedChangesDoNotHideWhatBecameOfTheCall(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load refusal texts", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	answers := map[string]string{}
	for name, ran := range map[string]*bool{"result lost": new(true), "run unknown": nil} {
		for _, calls := range []CallRecords{nil, savedChanges{}} {
			recovery := &Recovery{rejects: guidance.NewStaticRejectFormatter(hints), calls: calls}
			result, err := recovery.interruptedResult(t.Context(), "session", api.InvocationReceipt{Tool: "python", Invoked: ran})
			testutil.FailErr(t, "answer the call", err)
			state := fmt.Sprintf("%s, changes saved %t", name, calls != nil)
			if other, ok := answers[result.Content]; ok {
				t.Fatalf("%s reads the same as %s: %s", state, other, result.Content)
			}
			answers[result.Content] = state
		}
	}
}
