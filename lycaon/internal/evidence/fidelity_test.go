package evidence

import "testing"

// A registered shape that falls through to the default is indistinguishable
// from a novel MCP shape, so every registered shape has an explicit tier.
func TestFidelityClassifiesEveryRegisteredShape(t *testing.T) {
	want := map[string]string{
		ShapeFileRegion:      FidelityStructured,
		ShapeArtifact:        FidelityStructured,
		ShapeVisual:          FidelityStructured,
		ShapePageGeometry:    FidelityStructured,
		ShapeStructuredEvent: FidelityStructured,
		ShapeURL:             FidelityScraped,
		ShapeSurfaceSnapshot: FidelityScraped,
		ShapeCommand:         FidelityOpaque,
		ShapeOpaque:          FidelityOpaque,
	}
	registered := DefaultShapeRegistry().shapes
	if len(registered) != len(want) {
		t.Fatalf("registered shapes = %d, classified = %d", len(registered), len(want))
	}
	for shape := range registered {
		expected, ok := want[shape]
		if !ok {
			t.Fatalf("registered shape %q has no declared trust tier", shape)
		}
		if got := FidelityForShape(shape); got != expected {
			t.Fatalf("fidelity for %q = %q want %q", shape, got, expected)
		}
	}
}

func TestFidelityForUnknownShapeIsOpaque(t *testing.T) {
	if got := FidelityForShape("custom_timeline"); got != FidelityOpaque {
		t.Fatalf("unknown shape trust tier = %q want %q", got, FidelityOpaque)
	}
}

// For every declared tier, plus an empty and an undeclared one: a path is
// recorded only at a declared tier, and a record that carries no tier claims
// none rather than the highest.
func TestPathTierIsDeclaredOrRefused(t *testing.T) {
	tiers := append(append([]string(nil), fidelityTiers...), "", "observed")
	for _, tier := range tiers {
		declared := fidelityRank(tier) > 0
		var rec Record
		rec.touchPath(CitationRoots{}, "pkg/a.go", tier)
		if recorded := rec.Path != ""; recorded != declared {
			t.Errorf("tier %q: path recorded = %v", tier, recorded)
		}
		if got := pathTrustOnRecord(rec, "pkg/a.go"); declared && got != tier || !declared && got != "" {
			t.Errorf("tier %q: path trust %q", tier, got)
		}
		for _, known := range fidelityTiers {
			if !declared && fidelityRank(tier) >= fidelityRank(known) {
				t.Errorf("undeclared tier %q ranks with %q", tier, known)
			}
		}
	}
}

// For every registered shape and an unset one, a record that carries no tier
// lists its observed paths at its shape's declared tier, not at the highest.
func TestUntieredRecordCitesAtItsShapeTier(t *testing.T) {
	shapes := []string{""}
	for id := range DefaultShapeRegistry().shapes {
		shapes = append(shapes, id)
	}
	for _, shape := range shapes {
		rec := Record{Shape: shape, Path: "pkg/a.go", LineRanges: []LineRange{{Start: 1, End: 1}},
			recordPathIndex: recordPathIndex{grepLines: map[string]map[int]string{"pkg/b.go": {2: "x"}}}}
		want := FidelityForShape(shape)
		for _, c := range ObservedCitations(Ledger{Handles: map[string]Record{"h1": rec}}) {
			if c.Fidelity != want {
				t.Errorf("shape %q: %s %q cited at %q, want %q", shape, c.Kind, c.Token, c.Fidelity, want)
			}
		}
	}
}
