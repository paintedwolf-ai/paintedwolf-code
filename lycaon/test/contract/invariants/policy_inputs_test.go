package invariants_test

import (
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const anchorsFile = hostConfig + "anchors/catalog.yaml"

func TestBindingInputs(t *testing.T) {
	reg, err := anchor.LoadRegistryFromConfigRoot()
	if err != nil {
		t.Fatalf("load policy registry: %v", err)
	}
	ids := map[string]bool{}
	for _, b := range append(reg.AllInform(), reg.BindingsOn(anchor.PhaseEntered)...) {
		ids[string(b.On)] = true
	}
	var rows []string
	for id := range ids {
		rows = append(rows, "  - {id: "+id+", envelope: {}}")
	}
	sort.Strings(rows)
	const base = "anchors:\n  - {id: extra"
	suffix := "}\n" + strings.Join(rows, "\n")
	const kick = "on: gate.blocked\neffect: inform\nrender: coordinator-example\ninvariants: {trigger_class: "
	const templates = platformPack + "guidance/"
	guide := catalogPair("guidance-templates-have-inform-bindings", templates+"orphan.md", 0, "orphan", "Example", "", map[string]string{
		templates + "coordinator-closeout.md": "Done",
	})
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("anchor-bindings-close-over-catalog-and-templates", anchorsFile, 2, "extra", base+suffix, base+", envelope: {}"+suffix, nil),
		guide,
		catalogPair("kick-trigger-classes-are-structural", hostConfig+"bindings/example.yaml", 1, "example", kick+"phrase}", kick+"host_api}", map[string]string{
			anchorsFile: "anchors: [{id: gate.blocked, envelope: {}}]",
		}),
	})
}

func TestPolicyInputs(t *testing.T) {
	const reject = "message: 'Missing {{ paintedwolf."
	const field = "spec_version: '1.0'\nmessage: 'Use {{ paintedwolf."
	const unit = "id: EXAMPLE\nkind: invariant\nwhen: "
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("reject-template-vars-are-supplied", hintDir+"EXAMPLE.yaml", 1, "paintedwolf.absent", reject+"absent }}'", reject+"probe }}'", map[string]string{
			"lycaon/internal/oarcopy/facts.go":        "package oarcopy\nfunc FactsFromData() {}\n",
			"lycaon/internal/toolrejection/reject.go": "package toolrejection\nfunc CompleteFailureMetadata() {}\ntype ToolReject struct{ Code string; Data map[string]any }\nvar rejection = ToolReject{Code:\"EXAMPLE\", Data: map[string]any{\"probe\":true}}\n",
		}),
		catalogPair("stock-policy-copy-uses-frozen-bindings", hintDir+"EXAMPLE.yaml", 2, "message", field+"absent }}'", field+"next_steps }}'", map[string]string{
			"lycaon/internal/oar/check.go":    "package oar\nfunc DeclaresCopyFact() {}\n",
			"lycaon/internal/oarcore/copy.go": "package oarcore\nfunc ParseCopy() {}\n",
		}),
		catalogPair("shipped-policy-units-are-reachable", hintDir+"EXAMPLE.yaml", 3, "EXAMPLE", unit+"'false'", unit+"'true'", map[string]string{
			"lycaon/internal/guidance/copy.go": "package guidance\nfunc NormalizeRejectCodeView() {}\n",
		}),
		catalogPair("bundled-skills-name-no-spawnable-agent", platformPack+"skills/inspect/SKILL.md", 2, "path-explorer", "# Inspect\nAsk path-explorer.", "# Inspect\nAsk a worker.", map[string]string{
			"lycaon/internal/spawn/agents.go": "package spawn\nfunc AmbientAllowedAgents() {}\n",
		}),
	})
}
