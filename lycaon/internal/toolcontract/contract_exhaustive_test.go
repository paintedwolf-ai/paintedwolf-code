package toolcontract_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestAdmitsSessionAndLifecycleRefuseUnknown(t *testing.T) {
	t.Parallel()

	for _, scope := range []toolcontract.SessionScope{
		toolcontract.SessionScopeAny,
		toolcontract.SessionScopeWorkerChild,
		toolcontract.SessionScopeAddressed,
	} {
		c := toolcontract.Contract{SessionScope: scope}
		_ = c.AdmitsSession(false)
		_ = c.AdmitsSession(true)
	}

	if (toolcontract.Contract{SessionScope: toolcontract.SessionScope("unknown_scope")}).AdmitsSession(false) {
		t.Fatal("AdmitsSession(unknown_scope) = true, want false")
	}
	if (toolcontract.Contract{SessionScope: toolcontract.SessionScope("unknown_scope")}).AdmitsSession(true) {
		t.Fatal("AdmitsSession(unknown_scope, child=true) = true, want false")
	}

	for _, lc := range []toolcontract.Lifecycle{
		toolcontract.LifecycleReadOnly,
		toolcontract.LifecycleDBTransaction,
		toolcontract.LifecycleJournaledMutation,
		toolcontract.LifecycleDurableJob,
		toolcontract.LifecycleEffectAttempt,
		toolcontract.LifecycleEphemeralControl,
	} {
		c := toolcontract.Contract{Lifecycle: lc}
		_ = c.MutatesWorld()
		_ = c.Evidence()
		_ = c.Recovery()
	}

	unknownLC := toolcontract.Contract{Lifecycle: toolcontract.Lifecycle(99)}
	if !unknownLC.MutatesWorld() {
		t.Fatal("MutatesWorld(unknown) = false, want true (fail closed)")
	}
	if got := unknownLC.Evidence(); got != toolcontract.EvidenceAttempt {
		t.Fatalf("Evidence(unknown) = %v, want EvidenceAttempt", got)
	}
	if got := unknownLC.Recovery(); got != toolcontract.RecoveryAbandon {
		t.Fatalf("Recovery(unknown) = %v, want RecoveryAbandon", got)
	}
}
