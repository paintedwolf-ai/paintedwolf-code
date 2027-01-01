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
			for _, invoked := range []bool{true, false} {
				want := canWrite && (invoked || status == api.InvocationStatusInterrupted)
				rec := api.InvocationReceipt{Lifecycle: lifecycle.String(), Status: status, Invoked: invoked}
				if got := changesUnknown(rec); got != want {
					t.Errorf("%s call, %s, invoked %t: changes unknown = %t, want %t", lifecycle, status, invoked, got, want)
				}
			}
		}
	}
}
