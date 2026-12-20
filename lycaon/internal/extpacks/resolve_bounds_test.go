package extpacks

import (
	"testing"
)

func TestEffectiveCatalogWithOmittedBounds(t *testing.T) {
	t.Parallel()

	// Negative: nil catalog, missing retained input, and empty reasons return (nil, false).
	var nilCat *EffectiveCatalog
	if got, ok := nilCat.WithOmitted(t.Context(), map[string]string{"p1": "bad"}); ok || got != nil {
		t.Fatalf("nil.WithOmitted = (%v, %t), want (nil, false)", got, ok)
	}
	bare := &EffectiveCatalog{}
	if got, ok := bare.WithOmitted(t.Context(), map[string]string{"p1": "bad"}); ok || got != nil {
		t.Fatalf("bare.WithOmitted = (%v, %t), want (nil, false)", got, ok)
	}

	base := Resolve(t.Context(), ResolveInput{
		Omitted: map[string]string{"already-out": "prior reason"},
	})
	if got, ok := base.WithOmitted(t.Context(), nil); ok || got != nil {
		t.Fatalf("WithOmitted(nil) = (%v, %t), want (nil, false)", got, ok)
	}

	// Positive control: valid WithOmitted merges without mutating base.input.Omitted.
	next, ok := base.WithOmitted(t.Context(), map[string]string{"newly-out": "policy hold"})
	if !ok || next == nil || next.input == nil {
		t.Fatalf("WithOmitted(valid) = (%v, %t), want non-nil, true", next, ok)
	}
	if _, mutated := base.input.Omitted["newly-out"]; mutated {
		t.Fatal("WithOmitted mutated original catalog Omitted map")
	}
	if next.input.Omitted["already-out"] != "prior reason" || next.input.Omitted["newly-out"] != "policy hold" {
		t.Fatalf("merged Omitted = %v", next.input.Omitted)
	}
}
