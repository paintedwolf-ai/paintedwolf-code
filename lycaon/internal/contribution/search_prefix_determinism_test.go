package contribution

import (
	"strings"
	"testing"
)

func searchSourceUnits(packID, prefix string) []Input {
	return []Input{
		{
			Unit: Unit{
				ProviderPackID: packID,
				Kind:           KindMCPRequirement,
				Name:           "req",
				Body:           []byte(`{"provider": "stub", "tools": ["query"]}`),
			},
			Rank: RankDevice,
		},
		{
			Unit: Unit{
				ProviderPackID: packID,
				Kind:           KindCommand,
				Name:           "open",
				Body: []byte(`{
					"title": "Open",
					"execution": {"kind": "ui", "action": "focus_composer"}
				}`),
			},
			Rank: RankDevice,
		},
		{
			Unit: Unit{
				ProviderPackID: packID,
				Kind:           KindSearchSource,
				Name:           "items",
				Body: []byte(`{
					"prefix": "` + prefix + `",
					"title": "Items",
					"requirement": "` + packID + `:mcp-requirement:req",
					"tool": "query",
					"result": {"id": "id", "label": "label"},
					"activation": {"command": "` + packID + `:command:open"}
				}`),
			},
			Rank: RankDevice,
		},
	}
}

func TestDuplicateSearchPrefixRefusalIsDeterministicAndNamesAllContenders(t *testing.T) {
	t.Parallel()

	alpha := searchSourceUnits("pack.alpha", "@shared")
	beta := searchSourceUnits("pack.beta", "@shared")

	orders := [][]Input{
		append(append([]Input(nil), alpha...), beta...),
		append(append([]Input(nil), beta...), alpha...),
	}

	wantRefused := ID{Provider: "pack.beta", Kind: KindSearchSource, Name: "items"}
	wantWinner := ID{Provider: "pack.alpha", Kind: KindSearchSource, Name: "items"}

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
