package repomap_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
)

func TestDiffCallablesDuplicateKeysSuppressedAsAmbiguous(t *testing.T) {
	before := []repomap.CallableFact{
		{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h1", BodyHash: "b1"},
		{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h2", BodyHash: "b2"},
		{Kind: "function", Name: "clean", Scope: "", HeaderHash: "hc", BodyHash: "bc1"},
	}
	after := []repomap.CallableFact{
		{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h3", BodyHash: "b3"},
		{Kind: "function", Name: "clean", Scope: "", HeaderHash: "hc", BodyHash: "bc2"},
	}

	changes := repomap.DiffCallables("go", before, after)
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want 1 unambiguous change", changes)
	}
	if changes[0].Kind != repomap.CallableBodyChanged || changes[0].Name != "clean" {
		t.Fatalf("changes[0] = %+v, want body_changed clean", changes[0])
	}

	// Duplicate in after must also suppress matching unique before.
	changesAfterDup := repomap.DiffCallables("go",
		[]repomap.CallableFact{{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h1", BodyHash: "b1"}},
		[]repomap.CallableFact{
			{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h1", BodyHash: "b2"},
			{Kind: "function", Name: "dup", Scope: "", HeaderHash: "h1", BodyHash: "b3"},
		},
	)
	if len(changesAfterDup) != 0 {
		t.Fatalf("duplicate in after produced changes: %+v", changesAfterDup)
	}
}

func TestDiffCallablesDeterministicOrder(t *testing.T) {
	before := []repomap.CallableFact{
		{Kind: "function", Name: "bBody", Scope: "S", HeaderHash: "h1", BodyHash: "b1"},
		{Kind: "function", Name: "aSig", Scope: "S", HeaderHash: "h1", BodyHash: "b1"},
		{Kind: "function", Name: "zRem", Scope: "S", HeaderHash: "h1", BodyHash: "b1"},
	}
	after := []repomap.CallableFact{
		{Kind: "function", Name: "bBody", Scope: "S", HeaderHash: "h1", BodyHash: "b2"},
		{Kind: "function", Name: "aSig", Scope: "S", HeaderHash: "h2", BodyHash: "b1"},
		{Kind: "function", Name: "cNew", Scope: "S", HeaderHash: "h1", BodyHash: "b1"},
	}

	changes := repomap.DiffCallables("go", before, after)
	want := []struct {
		kind repomap.CallableChangeKind
		name string
	}{
		{repomap.CallableRemoved, "zRem"},
		{repomap.CallableSignatureChanged, "aSig"},
		{repomap.CallableBodyChanged, "bBody"},
		{repomap.CallableCreated, "cNew"},
	}
	if len(changes) != len(want) {
		t.Fatalf("got %d changes (%+v), want %d", len(changes), changes, len(want))
	}
	for i, w := range want {
		if changes[i].Kind != w.kind || changes[i].Name != w.name {
			t.Errorf("changes[%d] = {%s, %s}, want {%s, %s}", i, changes[i].Kind, changes[i].Name, w.kind, w.name)
		}
	}
}
