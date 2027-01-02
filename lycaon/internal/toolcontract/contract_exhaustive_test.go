package toolcontract_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestAdmitsSessionAndLifecycleRefuseUnknown(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		scope          toolcontract.SessionScope
		wantAddressed  bool
		wantWorkerOnly bool
	}{
		{toolcontract.SessionScopeAny, true, true},
		{toolcontract.SessionScopeWorkerChild, false, true},
		{toolcontract.SessionScopeAddressed, true, false},
	} {
		c := toolcontract.Contract{SessionScope: tc.scope}
		if got := c.AdmitsSession(false); got != tc.wantAddressed {
			t.Fatalf("AdmitsSession(%q, child=false) = %v, want %v", tc.scope, got, tc.wantAddressed)
		}
		if got := c.AdmitsSession(true); got != tc.wantWorkerOnly {
			t.Fatalf("AdmitsSession(%q, child=true) = %v, want %v", tc.scope, got, tc.wantWorkerOnly)
		}
	}

	if (toolcontract.Contract{SessionScope: toolcontract.SessionScope("unknown_scope")}).AdmitsSession(false) {
		t.Fatal("AdmitsSession(unknown_scope) = true, want false")
	}
	if (toolcontract.Contract{SessionScope: toolcontract.SessionScope("unknown_scope")}).AdmitsSession(true) {
		t.Fatal("AdmitsSession(unknown_scope, child=true) = true, want false")
	}

	for _, tc := range []struct {
		lc       toolcontract.Lifecycle
		mutates  bool
		evidence toolcontract.EvidencePolicy
		recovery toolcontract.RecoveryPolicy
	}{
		{toolcontract.LifecycleReadOnly, false, toolcontract.EvidenceResult, toolcontract.RecoveryNone},
		{toolcontract.LifecycleDBTransaction, true, toolcontract.EvidenceCommit, toolcontract.RecoveryOwner},
		{toolcontract.LifecycleJournaledMutation, true, toolcontract.EvidenceJournal, toolcontract.RecoveryJournal},
		{toolcontract.LifecycleDurableJob, true, toolcontract.EvidenceJob, toolcontract.RecoveryResume},
		{toolcontract.LifecycleEffectAttempt, true, toolcontract.EvidenceAttempt, toolcontract.RecoveryAbandon},
		{toolcontract.LifecycleEphemeralControl, false, toolcontract.EvidenceControl, toolcontract.RecoveryAbandon},
	} {
		c := toolcontract.Contract{Lifecycle: tc.lc}
		if got := c.MutatesWorld(); got != tc.mutates {
			t.Fatalf("MutatesWorld(%v) = %v, want %v", tc.lc, got, tc.mutates)
		}
		if got := c.Evidence(); got != tc.evidence {
			t.Fatalf("Evidence(%v) = %v, want %v", tc.lc, got, tc.evidence)
		}
		if got := c.Recovery(); got != tc.recovery {
			t.Fatalf("Recovery(%v) = %v, want %v", tc.lc, got, tc.recovery)
		}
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
