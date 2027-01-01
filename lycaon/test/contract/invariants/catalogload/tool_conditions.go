package catalogload

import (
	"fmt"
	"slices"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/vocabulary"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const conditionsSource = "lycaon/internal/conditions/core.go"

var toolConditions = []invariants.Invariant{{
	// A condition that no known name makes true shows no difference between
	// tools, so this does not see it. Nor does it see whether the host judges
	// what a call changes; the sweeps of a project's write rule run every such call.
	Name:    "rules-recognise-the-tools-offered-today",
	Claim:   "A condition that tells tools apart must hold for an offered tool, and the write condition for exactly the offered tools that can change files.",
	Anchors: []invariants.Anchor{invariants.Func("internal/conditions", "NewDefaultRegistry"), invariants.Func("internal/toolcontract", "FileChangingTools")},
	Check: func(r *invariants.Run) {
		cfg := nativeManifest(r)
		r.Expect(len(cfg.AllTools()), "offered tools")
		faults, err := toolConditionFaults(ruleConditions(r), cfg)
		r.Must(err)
		for _, fault := range faults {
			r.ReportInput(snib.InputSite{File: conditionsSource, Key: fault.key}, invariants.ID{Call: "check", Finding: "violation", Key: fault.key}, "%s", fault.text)
		}
	},
}}

type toolConditionFault struct{ key, text string }

// toolConditionFaults compares what the conditions say about a tool with what
// the catalog declares about it.
func toolConditionFaults(reg *conditions.ConditionRegistry, cfg nativemanifest.Config) ([]toolConditionFault, error) {
	offered := cfg.AllTools()
	everything := func(string) bool { return true }
	changing := slices.Concat(cfg.PathMutatingTools(), cfg.FileChanges.LandsWorkerFiles,
		toolcontract.FileChangingTools(everything, toolcontract.AllCommandEffects()))
	for tool, capabilities := range cfg.ExecutionCapabilities {
		if slices.Contains(capabilities, string(toolcontract.CapabilityFileChange)) {
			changing = append(changing, tool)
		}
	}
	arguments := map[string]any{"agent_type": "implementer"}
	for _, destination := range cfg.FileChanges.WhenArg {
		arguments[destination] = "saved"
	}

	var faults []toolConditionFault
	for _, entry := range vocabulary.ExportCatalog() {
		if entry.Parameterized || !reg.Has(entry.ID) || vocabulary.PropertiesOf(entry.ID).Reads != 0 {
			continue
		}
		holds := func(tool string) (bool, error) {
			return reg.Evaluate(entry.ID, conditions.EvalContext{ToolName: tool, ToolArgs: arguments})
		}
		retired, err := anyTool(cfg.AllOperations(), holds)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.ID, err)
		}
		current, err := anyTool(offered, holds)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", entry.ID, err)
		}
		if retired && !current {
			faults = append(faults, toolConditionFault{entry.ID, entry.ID + " holds only for operations that no agent can call"})
		}
	}
	for _, tool := range offered {
		_, destination := cfg.FileChanges.WhenArg[tool]
		can := slices.Contains(changing, tool)
		// What a call changes is judged only for a call that can change files.
		writes, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: tool, ToolArgs: arguments, ChangesFiles: can && !destination})
		if err != nil {
			return nil, err
		}
		if writes != can {
			faults = append(faults, toolConditionFault{tool, fmt.Sprintf("tool_is_write is %t for %s, and the catalog says %t", writes, tool, can)})
		}
	}
	return faults, nil
}

func anyTool(names []string, holds func(string) (bool, error)) (bool, error) {
	for _, name := range names {
		if held, err := holds(name); held || err != nil {
			return held, err
		}
	}
	return false, nil
}
