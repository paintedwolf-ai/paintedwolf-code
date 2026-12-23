package projectsource

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
)

// For every declared plan kind: the recorded change and ledger op, the entry
// kind and the recovery binding follow its declared traits; a journal with an
// undeclared kind does not decode.
func TestSourcePlanKindsRecordTheirDeclaredTraits(t *testing.T) {
	for _, stored := range db.AllSourceMutationKindValues() {
		traits, ok := sourcePlanKinds[stored]
		if !ok {
			t.Fatalf("stored mutation %q has no plan", stored)
		}
		kind := sourcePlanKind(stored)
		if kind == sourcePlanBatchWrite {
			continue
		}
		plan := sourceMutationPlan{Kind: kind, RootID: "r", Path: "a.txt", EntryRecoveryKey: "key"}
		in := plan.ledgerInput("op")
		if in.Op != traits.op {
			t.Errorf("%s: ledger op %q, want %q", kind, in.Op, traits.op)
		}
		if (in.NativeRecovery != nil) != traits.recovery {
			t.Errorf("%s: recovery binding %v, declared %t", kind, in.NativeRecovery, traits.recovery)
		}
		changes := plan.sourceChanges()
		if len(changes) != 1 || changes[0].Op != traits.op {
			t.Fatalf("%s: changes %+v, want one %q", kind, changes, traits.op)
		}
		if (changes[0].IsDir != nil) != traits.lifecycle {
			t.Errorf("%s: entry kind carried = %t, lifecycle = %t", kind, changes[0].IsDir != nil, traits.lifecycle)
		}
		var decoded sourceMutationPlan
		raw, _ := json.Marshal(plan)
		if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Kind != kind {
			t.Errorf("%s: round trip = %q, %v", kind, decoded.Kind, err)
		}
	}
	var decoded sourceMutationPlan
	if err := json.Unmarshal([]byte(`{"kind":"undeclared"}`), &decoded); err == nil {
		t.Error("an undeclared plan kind must not decode")
	}
}
