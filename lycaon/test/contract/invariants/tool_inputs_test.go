package invariants_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

func TestSessionInputs(t *testing.T) {
	const spill = "scenarios:\n  - data:\n      spill_path: "
	const gate = "id: research_satisfied\npurpose: Research\n"
	const limits = hostConfig + "session.yaml"
	var config strings.Builder
	typ := reflect.TypeOf(settings.SessionLimits{})
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		switch name {
		case "", "-", "max_tool_result_bytes", "max_coordinator_loop_cycles":
		default:
			config.WriteString(name + ": 1\n")
		}
	}
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("catalog-spill-path-fixtures-are-relative", platformPack+"examples.yaml", 3, "spill_path", spill+"/tool-output/item", spill+"tool-output/item", map[string]string{
			"lycaon/internal/tooloutput/spill.go": "package tooloutput\nfunc IsAgentWireSpillRel() {}\n",
		}),
		catalogPair("gate-feedback-satisfy-arms-are-selectable", platformPack+"guidance/gate-feedback/research_satisfied.yaml", 1, "research_satisfied", gate+"satisfy_auto: [Continue]", gate+"satisfy_coordinator: [Continue]", map[string]string{
			manifestFuncs: "package definition\nfunc EffectiveAdvancePolicy() {}\n",
			demoPath:      manifestHead + "phases:\n  - {id: work, activity_label: Working, gates: [research_satisfied], advance: {when_gate_met: coordinator}}\n",
		}),
		catalogPair("session-yaml-keys-match-session-limits", limits, 1, "max_tool_result_bytes", "max_tool_result_bytes: 100\n"+config.String(), config.String(), map[string]string{
			"lycaon/internal/settings/limits.go": "package settings\ntype SessionLimits struct{}\n",
		}),
	})
}

const exampleSchema = "description: Example\nschema: {type: object}\n"

func TestToolInputs(t *testing.T) {
	const prompts = platformPack + "agents/prompts/"
	const partial = prompts + "partials/step.md"
	const property = "description: Inspect\nschema:\n  properties:\n    paths:\n      description: Input paths\n      items:\n        properties:\n          path: {type: string"
	prompt := catalogPair("prompt-partials-are-reachable", partial, 0, "step.md", "No step.", "{% include \"partials/step.md\" %}", map[string]string{partial: "Step"})
	prompt.input = prompts + "start.md"
	checkInputs(t, catalogload.Family, []inputPair{
		prompt,
		catalogPair("policy-copy-names-declared-evidence-handles", hintDir+"example.yaml", 2, "web_search", "message: |\n  Cite web_search#1", "message: |\n  Cite web#1", map[string]string{
			"lycaon/internal/evidence/binding.go":  "package evidence\nfunc LoadBinding() {}\n",
			hostConfig + "next-steps/example.yaml": "{}",
		}),
		catalogPair("tool-schema-properties-are-described", toolSchemas+"inspect.yaml", 8, "inspect.paths[].path", property+"}", property+", description: Path}", map[string]string{
			"lycaon/internal/toolschema/config.go":     "package toolschema\nfunc LoadSchemaDirWithOperations() {}\n",
			toolConfig + "operation-schemas/read.yaml": exampleSchema,
		}),
	})
}

func TestToolListInputs(t *testing.T) {
	cfg, err := nativemanifest.Load()
	if err != nil {
		t.Fatalf("load native tool manifest: %v", err)
	}
	native := map[string]string{"lycaon/internal/nativemanifest/config.go": "package nativemanifest\nfunc Load() {}\n"}
	for _, name := range cfg.AllTools() {
		native[toolSchemas+name+".yaml"] = exampleSchema
	}
	profile := map[string]string{
		"lycaon/internal/sandbox/profile.go": "package sandbox\nfunc LoadToolProfiles() {}\n",
		toolConfig + "profiles/worker.yaml":  "id: worker\ntools: {summarize: sticky}",
		toolSchemas + "example.yaml":         exampleSchema,
	}
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("tool-schemas-match-the-native-manifest", toolSchemas+"undeclared.yaml", 1, "undeclared", exampleSchema, "", native),
		catalogPair("profile-tools-have-schemas", toolSchemas+"summarize.yaml", 0, "summarize", "", exampleSchema, profile),
	})
}
