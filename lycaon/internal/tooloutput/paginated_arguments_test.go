package tooloutput

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestUnpaginatedMissingArgsFollowsCatalog(t *testing.T) {
	for _, name := range toolcontract.ContractNames() {
		contract, ok := toolcontract.Lookup(name)
		if !ok {
			continue
		}
		got := unpaginatedMissingArgs(name, map[string]any{})
		if !slices.Equal(got, contract.PaginatedArguments) {
			t.Errorf("unpaginatedMissingArgs(%q, empty) = %v, want %v", name, got, contract.PaginatedArguments)
		}
		for _, arg := range contract.PaginatedArguments {
			var sample any = 10
			switch arg {
			case "symbol":
				sample = "Foo"
			case "paths", "ranges":
				sample = []any{"a"}
			}
			if missing := unpaginatedMissingArgs(name, map[string]any{arg: sample}); missing != nil {
				t.Errorf("unpaginatedMissingArgs(%q, {%s}) = %v, want nil", name, arg, missing)
			}
		}
	}
}
