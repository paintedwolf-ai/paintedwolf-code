package execution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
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
