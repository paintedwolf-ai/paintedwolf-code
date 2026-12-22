package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestWireEnumInputs(t *testing.T) {
	const spec = "docs/openapi.yaml"
	const types = "lycaon-den/src/api/types.ts"
	const preamble = "openapi: 3.1.0\npaths: {}\ncomponents:\n  schemas:\n"
	checkInputs(t, specsync.Family, []inputPair{
		{
			name: "background-termination-reasons-match-the-wire",
			files: map[string]string{
				"lycaon/internal/bgprocess/state.go": "package bgprocess\ntype TerminationReason string\nconst Done TerminationReason = \"done\"\n",
			},
			input:   spec,
			valid:   preamble + "    BackgroundProcessTerminationReason: {type: string, enum: [done]}\n",
			invalid: preamble + "    BackgroundProcessTerminationReason: {type: string, enum: [done, lost]}\n",
			sites:   []invariants.Finding{{File: spec, Line: 5, Key: "lost"}},
		},
		{
			name: "string-enums-match-openapi-and-types",
			files: map[string]string{
				"lycaon/pkg/api/color.go": "package api\ntype Color string\nconst Red Color = \"red\"\n",
				spec:                      preamble + "    Color: {type: string, enum: [red]}\n",
			},
			input:   types,
			valid:   "interface Types {\n        Color: \"red\";\n}\n",
			invalid: "interface Types {\n        Color: \"red\" | \"blue\";\n}\n",
			sites:   []invariants.Finding{{File: types, Line: 2, Key: "blue"}},
		},
	})
}
