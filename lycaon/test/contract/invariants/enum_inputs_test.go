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
	const labels = "lycaon-den/src/chat/session/thinking-activity-label.ts"
	const slots = "lycaon-den/src/settings/extensions/scanners-catalog-model.ts"
	const schema = "lycaon/config/packs/painted-wolf/platform/tools/schemas/"
	const verdict = "description: Review\ntags: [review]\nschema:\n  type: object\n  $defs:\n    coverage_review:\n" +
		"      additionalProperties: false\n      required: [assessments]\n      properties:\n        assessments:\n          items:\n" +
		"            additionalProperties: false\n            required: [disposition]\n            properties:\n              disposition: {enum: "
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
		{
			name: "redaction-sources-match-the-wire",
			files: map[string]string{
				"lycaon/pkg/api/redact.go": "package api\ntype RedactionSource string\nconst Rule RedactionSource = \"rule\"\n",
			},
			input:   "lycaon/internal/secretmatch/redact.go",
			valid:   "package secretmatch\ntype RedactionSource string\nconst Rule RedactionSource = \"rule\"\n",
			invalid: "package secretmatch\ntype RedactionSource string\nconst Rule RedactionSource = \"unknown\"\n",
			sites:   []invariants.Finding{{File: "internal/secretmatch/redact.go", Line: 3, Key: "Rule"}},
		},
		{
			name: "scanner-slots-match-go", input: slots,
			valid:   "export const SCANNER_SLOTS = [\"sast\", \"sca\", \"secret\"] as const;\n",
			invalid: "export const SCANNER_SLOTS = [\"sca\", \"sast\", \"secret\"] as const;\n",
			sites:   []invariants.Finding{{File: slots, Line: 1, Key: "SCANNER_SLOTS"}},
		},
		{
			name: "wait-triggers-agree",
			files: map[string]string{
				schema + "wait.yaml":                              "schema: {properties: {conditions: {items: {properties: {kind: {enum: [wake]}}}}}}\n",
				"lycaon/internal/coordinator/loopwake/trigger.go": "package loopwake\ntype WaitTrigger string\nconst Wake WaitTrigger = \"wake\"\n",
			},
			input:   labels,
			valid:   "const WAIT_CONDITION_LABELS = {\n wake: 'Wake',\n};\n",
			invalid: "const WAIT_CONDITION_LABELS = {\n wake: 'Wake',\n lost: 'Lost',\n};\n",
			sites:   []invariants.Finding{{File: labels, Line: 3, Key: "lost"}},
		},
		{
			name: "verdict-coverage-matches-the-wire",
			files: map[string]string{
				spec: preamble + "    CoverageReview: {required: [assessments], properties: {assessments: {}}}\n" +
					"    CoverageAssessment: {required: [disposition], properties: {disposition: {enum: [done]}}}\n",
			},
			input:   schema + "submit_verdict.yaml",
			valid:   verdict + "[done]}\n",
			invalid: verdict + "[done, lost]}\n",
			sites:   []invariants.Finding{{File: schema + "submit_verdict.yaml", Line: 15, Key: "lost"}},
		},
	})
}
