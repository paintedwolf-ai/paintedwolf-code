package invariants_test

import (
	"fmt"
	"strings"
	"testing"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

func TestWireEnumInputs(t *testing.T) {
	const spec = "docs/openapi.yaml"
	const types = "lycaon-den/src/api/types.ts"
	const preamble = "openapi: 3.1.0\npaths: {}\ncomponents:\n  schemas:\n"
	const slots = "docs/openapi/vocab/ScanCategory.yaml"
	const schema = "lycaon/config/packs/painted-wolf/platform/tools/schemas/"
	const labels = "lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml"
	const groups = "lycaon-den/src/api/vocab-groups.generated.ts"
	const groupsHeader = "export function isTaskStateTerminal(state: string) { return TASK_STATE_GROUPS[state].length > 0; }\n"
	const verdictMembers = "lycaon/config/packs/painted-wolf/platform/host/verdict-members.yaml"
	const legHead = "description: Review\ntags: [review]\nschema:\n  type: object\n  properties:\n"
	const delivery = "lycaon/config/packs/painted-wolf/platform/tools/operation-schemas/deliveries_insert.yaml"
	const verdictHead = "citations: {type: array}\nmembers:\n    decision: {type: string}\n"
	assessment := func(head, dispType, dispositions string) string {
		return head + "    coverage_review:\n" +
			"      type: object\n      additionalProperties: false\n      required: [assessments]\n      properties:\n        assessments:\n          type: array\n          items:\n" +
			"            type: object\n            additionalProperties: false\n            required: [disposition]\n            properties:\n              disposition: {type: " + dispType + ", enum: " + dispositions + "}\n"
	}
	var categories, screens strings.Builder
	categories.WriteString("name: ScanCategory\nvalues:\n")
	for _, slot := range scancatalog.SlotCategories() {
		fmt.Fprintf(&categories, "  - {id: %s, groups: [slot]}\n", slot)
	}
	screens.WriteString("package secretmatch\ntype ScreenSurface string\n")
	surfaces := api.AllApprovalSecretSurfaceValues()
	wired := make([]string, len(surfaces))
	for i, surface := range surfaces {
		wired[i] = string(surface)
		fmt.Fprintf(&screens, "const Surface%d ScreenSurface = %q\n", i, surface)
	}
	last := len(wired) - 1
	checkInputs(t, specsync.Family, []inputPair{
		{
			name: "background-termination-reasons-match-the-wire",
			files: map[string]string{
				"lycaon/internal/bgprocess/state.go": "package bgprocess\ntype TerminationReason string\nconst Done TerminationReason = \"done\"\n",
			},
			input:   spec,
			valid:   preamble + "    BackgroundProcessTerminationReason: {type: string, enum: [done]}\n",
			invalid: preamble + "    BackgroundProcessTerminationReason: {type: string, enum: [done, lost]}\n",
			sites:   []invariants.Finding{{Call: "agree_1", Name: "only_in_declared", File: spec, Line: 5, Key: "lost"}},
		},
		{
			name: "string-enums-match-openapi-and-types",
			files: map[string]string{
				"lycaon/pkg/api/color.go": "package api\ntype Color string\nconst Red Color = \"red\"\nconst Blue = Color(\"blue\")\n",
				spec:                      preamble + "    Color: {type: string, enum: [red, blue]}\n",
			},
			input:   types,
			valid:   "interface Types {\n        Color: \"red\" | \"blue\";\n}\n",
			invalid: "interface Types {\n        Color: \"red\";\n}\n",
			sites:   []invariants.Finding{{Call: "enum_ts_color", Name: "only_in_declared", File: "lycaon/pkg/api/color.go", Line: 4, Column: 7, Key: "blue"}},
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
			sites:   []invariants.Finding{{Call: "enum_ts_color", Name: "only_in_registered", File: types, Line: 2, Key: "blue"}},
		},
		{
			name: "redaction-sources-match-the-wire",
			files: map[string]string{
				"lycaon/pkg/api/redact.go": "package api\ntype RedactionSource string\nconst Rule RedactionSource = \"rule\"\n",
			},
			input:   "lycaon/internal/secretmatch/redact.go",
			valid:   "package secretmatch\ntype RedactionSource string\nconst Rule RedactionSource = \"rule\"\n",
			invalid: "package secretmatch\ntype RedactionSource string\nconst Rule RedactionSource = \"unknown\"\n",
			sites:   []invariants.Finding{{File: "lycaon/internal/secretmatch/redact.go", Line: 3, Column: 7, Key: "Rule"}},
		},
		{
			name: "scanner-slots-match-go", input: slots,
			files:   map[string]string{"lycaon/internal/scan/catalog/slots.go": "package catalog\nfunc SlotCategories() {}\n"},
			valid:   categories.String() + "  - {id: all}\n",
			invalid: strings.Replace(categories.String(), ", groups: [slot]", "", 1),
			sites: []invariants.Finding{
				{Call: "agree_4", Name: "only_in_registered", File: "lycaon/internal/scan/catalog/slots.go", Line: 2, Column: 6, Key: scancatalog.SlotCategories()[0]},
				{File: slots, Line: 3, Key: scancatalog.SlotCategories()[0]},
			},
		},
		{
			name: "secret-screen-surfaces-match-the-wire", input: spec,
			files: map[string]string{
				"lycaon/internal/secretmatch/screen.go": screens.String(),
				"lycaon/pkg/api/surface.go":             "package api\ntype ApprovalSecretSurface string\n",
			},
			valid:   preamble + "    ApprovalSecretSurface: {enum: [" + strings.Join(wired, ", ") + "]}\n",
			invalid: preamble + "    ApprovalSecretSurface: {enum: [" + strings.Join(wired[:last], ", ") + "]}\n",
			sites:   []invariants.Finding{{File: "lycaon/internal/secretmatch/screen.go", Line: last + 3, Column: 7, Key: wired[last]}},
		},
		{
			name: "retry-reasons-match-the-wire", input: "lycaon/internal/llm/providerretry/reason.go",
			files:   map[string]string{"lycaon/pkg/api/retry.go": "package api\ntype LLMRetryReason string\nconst Busy LLMRetryReason = \"busy\"\n"},
			valid:   "package providerretry\ntype RetryReason string\nconst Busy RetryReason = \"busy\"\n",
			invalid: "package providerretry\ntype RetryReason string\nconst Busy RetryReason = \"busy\"\nconst Lost RetryReason = \"lost\"\n",
			sites:   []invariants.Finding{{Call: "agree_3", Name: "only_in_declared", File: "lycaon/internal/llm/providerretry/reason.go", Line: 4, Column: 7, Key: "lost"}},
		},
		{
			name: "grouped-vocabularies-match-generated-go-and-den", input: groups,
			files: map[string]string{
				"docs/openapi/vocab/TaskState.yaml":   "name: TaskState\ngroups: {terminal: Finished tasks}\nvalues:\n  - {id: open}\n  - {id: done, groups: [terminal]}\n",
				"lycaon-den/src/tasks/task-status.ts": "import { isTaskStateTerminal } from \"../api/vocab-groups.generated\";\nexport const finished = isTaskStateTerminal(\"done\");\n",
				"lycaon/internal/task/state.go":       "package task\nimport \"github.com/lycaon/lycaon/pkg/api\"\nfunc waiting(s api.TaskState) bool { return s == api.TaskStateOpen || s == \"\" || !s.IsTerminal() }\n",
				"lycaon/pkg/api/task_state.generated.go": `package api
type TaskState string
const TaskStateOpen TaskState = "open"
const TaskStateDone TaskState = "done"
func (s TaskState) IsTerminal() bool { switch s { case TaskStateDone: return true }; return false }
func TaskStateTerminalValues() []TaskState { return []TaskState{TaskStateDone} }
`,
			},
			valid:   groupsHeader + "const TASK_STATE_GROUPS = {\n  open: [],\n  done: [\"terminal\"],\n};\n",
			invalid: groupsHeader + "const TASK_STATE_GROUPS = {\n  open: [\"terminal\"],\n  done: [\"terminal\"],\n};\n",
			sites:   []invariants.Finding{{Call: "den_member_groups_taskstate_open", Name: "only_in_registered", File: groups, Line: 3, Key: "terminal"}},
		},
		{
			name: "wait-triggers-agree",
			files: map[string]string{
				schema + "wait.yaml":                              "schema: {properties: {conditions: {items: {properties: {kind: {enum: [wake]}}}}}}\n",
				"lycaon/internal/coordinator/loopwake/trigger.go": "package loopwake\ntype WaitTrigger string\nconst Wake WaitTrigger = \"wake\"\n",
			},
			input:   labels,
			valid:   "wait_conditions:\n  - {kind: wake}\n",
			invalid: "wait_conditions:\n  - {kind: wake}\n  - {kind: lost}\n",
			sites:   []invariants.Finding{{Call: "agree_6", Name: "only_in_registered", File: labels, Line: 3, Key: "lost"}},
		},
		{
			name: "verdict-coverage-matches-the-wire",
			files: map[string]string{
				spec: preamble + "    CoverageReview: {type: object, required: [assessments], properties: {assessments: {type: array, items: {$ref: '#/components/schemas/CoverageAssessment'}}}}\n" +
					"    CoverageAssessment: {type: object, required: [disposition], properties: {disposition: {$ref: '#/components/schemas/CoverageDisposition'}}}\n" +
					"    CoverageDisposition: {type: string, enum: [done]}\n",
				delivery: assessment(legHead, "string", "[done]"),
			},
			input:   verdictMembers,
			valid:   assessment(verdictHead, "string", "[done]"),
			invalid: assessment(verdictHead, "integer", "[done]"),
			sites:   []invariants.Finding{{File: verdictMembers, Line: 5, Key: "verdicts.verdict.coverage_review"}},
		},
		{
			name:  "worker-state-reasons-match-the-wire",
			input: "lycaon/internal/workerstate/state.go",
			files: map[string]string{
				"lycaon/pkg/api/worker_state.go": "package api\ntype WorkerStateReason string\nconst Paused WorkerStateReason = \"paused\"\n",
			},
			valid:   "package workerstate\ntype Reason string\nconst Paused Reason = \"paused\"\n",
			invalid: "package workerstate\ntype Reason string\nconst Paused Reason = \"paused\"\nconst Lost Reason = \"lost\"\n",
			sites:   []invariants.Finding{{Call: "worker_state_reasons", Name: "only_in_declared", File: "lycaon/internal/workerstate/state.go", Line: 4, Column: 7, Key: "lost"}},
		},
	})
}
