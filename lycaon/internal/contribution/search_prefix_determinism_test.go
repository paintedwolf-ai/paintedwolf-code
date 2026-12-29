package contribution

import (
	"strings"
	"testing"
)

func searchSourceUnits(packID, prefix string) []Input {
	return []Input{
		{
			UnitID:         packID + ":req",
			Kind:           KindMCPRequirement,
			ProviderPackID: packID,
			Body:           []byte(`{"provider": "stub", "tools": ["query"]}`),
		},
		{
			UnitID:         packID + ":open",
			Kind:           KindCommand,
			ProviderPackID: packID,
			Body: []byte(`{
				"title": "Open",
				"execution": {"kind": "ui", "action": "focus_composer"}
			}`),
		},
		{
			UnitID:         packID + ":items",
			Kind:           KindSearchSource,
			ProviderPackID: packID,
			Body: []byte(`{
				"prefix": "` + prefix + `",
				"title": "Items",
				"requirement": "` + packID + `:req",
				"tool": "query",
				"result": {"id": "id", "label": "label"},
				"activation": {"command": "` + packID + `:open"}
			}`),
		},
	}
}

func TestDuplicateSearchPrefixRefusalIsDeterministicAndNamesAllContenders(t *testing.T) {
	t.Parallel()

	alpha := searchSourceUnits("org/alpha", "@shared")
	beta := searchSourceUnits("org/beta", "@shared")

	orders := [][]Input{
		append(append([]Input(nil), alpha...), beta...),
		append(append([]Input(nil), beta...), alpha...),
	}

	wantRefused := ID{Provider: "org/beta", Name: "items"}
	wantWinner := ID{Provider: "org/alpha", Name: "items"}

	for orderIdx, units := range orders {
		for iter := range 20 {
			res := Compile(CompileInput{Units: units})
			var prefixFaults []Fault
			for _, f := range res.Faults {
				if strings.Contains(f.Message, `search prefix "@shared"`) {
					prefixFaults = append(prefixFaults, f)
				}
			}
			if len(prefixFaults) != 1 {
				t.Fatalf("order %d iter %d: got %d prefix faults (%+v), want 1", orderIdx, iter, len(prefixFaults), prefixFaults)
			}
			f := prefixFaults[0]
			if f.Unit != wantRefused {
				t.Fatalf("order %d iter %d: refused unit = %s, want %s", orderIdx, iter, f.Unit, wantRefused)
			}
			if !strings.Contains(f.Message, wantWinner.String()) || !strings.Contains(f.Message, wantRefused.String()) {
				t.Fatalf("order %d iter %d: fault message %q must name both %s and %s", orderIdx, iter, f.Message, wantWinner, wantRefused)
			}
		}
	}
}
