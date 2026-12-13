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

	assertPanics(t, "AdmitsSession unknown", func() {
		_ = (toolcontract.Contract{SessionScope: toolcontract.SessionScope("unknown_scope")}).AdmitsSession(false)
	})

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

	unknownLC := toolcontract.Contract{Lifecycle: toolcontract.Lifecycle("unknown_lifecycle")}
	assertPanics(t, "MutatesWorld unknown", func() { _ = unknownLC.MutatesWorld() })
	assertPanics(t, "Evidence unknown", func() { _ = unknownLC.Evidence() })
	assertPanics(t, "Recovery unknown", func() { _ = unknownLC.Recovery() })
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected panic, got none", label)
		}
	}()
	fn()
}
