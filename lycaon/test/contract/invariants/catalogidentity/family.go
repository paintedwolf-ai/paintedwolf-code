// Package catalogidentity holds the invariants that keep a command catalog
// role a typed declaration: no effect requirement any command declares
// decides which command holds the role.
package catalogidentity

import (
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the catalog identity rule table.
var Family = invariants.Family{Name: "catalog-identity", Invariants: []invariants.Invariant{
	{
		Name:  "program-selector-is-declared-not-inferred",
		Claim: "In the shipped catalog exactly one command declares program_selector; it is the external launch form, and each of its modes requires external-exec.",
		Anchors: []invariants.Anchor{
			invariants.Dir("lycaon/config/packs/painted-wolf/platform/tools/command-language-v1"),
			invariants.Decl("internal/toolcontract", "LanguageCatalog.ProgramSelector"),
			invariants.Func("internal/toolcontract", "BuildCommandReach"),
			invariants.Func("internal/toolcontract", "cloneCompiledLanguageV1"),
		},
		Check: programSelectorIsDeclaredNotInferred,
	},
}}

// In the shipped catalog exactly one command declares
// program_selector; it is the external launch form, and each of its modes
// requires external-exec. Adding any effect requirement the catalog uses to
// every mode of every other command keeps the declaration valid and leaves
// selector identity unchanged: the same selector, and withholding the selector
// mark hides that command and no other name. Declaring any second command a
// selector is refused by validation and by the reach tables with a typed
// CommandReachCatalogError.
func programSelectorIsDeclaredNotInferred(r *invariants.Run) {
	language, err := toolcontract.LanguageV1()
	r.Must(err)
	checkLanguage(r, language)
}

func checkLanguage(r *invariants.Run, language toolcontract.LanguageCatalog) {
	declared := 0
	for _, spec := range language.Commands {
		if spec.ProgramSelector {
			declared++
		}
	}
	if declared != 1 {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "language v%d declares %d program selectors; want exactly one", language.Version, declared)
		return
	}
	shipped, err := toolcontract.BuildCommandReach(language)
	r.Must(err)
	selector := shipped.ProgramSelector()
	if language.Version == toolcontract.LanguageVersion {
		if got := toolcontract.ExternalLaunchForm(); got != selector {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "external launch form is %q, want declared selector %q", got, selector)
		}
	}
	names, full, hidden := reachInputs(language)
	r.Expect(len(names), "command names, aliases and tools")
	spellings := []string{selector}
	for _, spec := range language.Commands {
		if spec.Name == selector {
			spellings = append(spellings, spec.Aliases...)
		}
	}
	checkSelectorVisibility(r, "shipped", shipped, spellings, names, full, hidden)

	requirements := map[string]bool{}
	for _, spec := range language.Commands {
		for _, effect := range spec.Effects {
			for _, requirement := range effect.Requires {
				requirements[requirement] = true
			}
		}
	}
	r.Expect(len(requirements), "declared effect requirements")
	for requirement := range requirements {
		label := "adding " + requirement + " to every non-selector mode"
		mutated := withRequirement(language, requirement)
		if err := mutated.ValidateDeclarations(); err != nil {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s fails validation: %v", label, err)
			continue
		}
		reach, err := toolcontract.BuildCommandReach(mutated)
		if err != nil {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s refuses reach: %v", label, err)
			continue
		}
		if got := reach.ProgramSelector(); got != selector {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s moves the program selector from %q to %q", label, selector, got)
		}
		checkSelectorVisibility(r, label, reach, spellings, names, full, hidden)
	}

	for i, spec := range language.Commands {
		if spec.ProgramSelector {
			stripped := withCommands(language)
			for j := range stripped.Commands[i].Effects {
				stripped.Commands[i].Effects[j].Requires = slices.DeleteFunc(slices.Clone(stripped.Commands[i].Effects[j].Requires), isExternalExec)
			}
			if stripped.ValidateDeclarations() == nil {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "program selector %q validates without external-exec", spec.Name)
			}
			continue
		}
		second := withRequirement(language, externalExec(language))
		second.Commands[i].ProgramSelector = true
		if second.ValidateDeclarations() == nil {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "a second program selector %q validates", spec.Name)
		}
		var refusal *toolcontract.CommandReachCatalogError
		if _, err := toolcontract.BuildCommandReach(second); !errors.As(err, &refusal) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "a second program selector %q builds reach tables: %v", spec.Name, err)
		}
	}
}

// checkSelectorVisibility reports when withholding the selector mark does not
// hide exactly the selector's spellings: one stays reachable, or another
// name's reach changes.
func checkSelectorVisibility(r *invariants.Run, label string, reach *toolcontract.CommandReach, spellings, names []string, full, hidden map[string]bool) {
	if !reach.Reachable(spellings[0], full) {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: program selector %q is unreachable with every mark held", label, spellings[0])
	}
	for _, name := range names {
		if slices.Contains(spellings, name) {
			if reach.Reachable(name, hidden) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: program selector spelling %q is reachable without the selector mark", label, name)
			}
			continue
		}
		if reach.Reachable(name, full) != reach.Reachable(name, hidden) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: the selector mark changes reach of %q", label, name)
		}
	}
}

// reachInputs returns every name reach resolves (commands, aliases and
// catalog tools) and the held sets that admit every effect axis and tool
// gate, with and without the program selector mark.
func reachInputs(language toolcontract.LanguageCatalog) ([]string, map[string]bool, map[string]bool) {
	var names []string
	full := map[string]bool{"command": true}
	for _, mark := range toolcontract.ReachCommandMarks() {
		full[mark] = true
	}
	for _, spec := range language.Commands {
		names = append(names, spec.Name)
		names = append(names, spec.Aliases...)
	}
	for _, tool := range language.Tools {
		names = append(names, tool.Tool)
		full[tool.Tool] = true
	}
	hidden := map[string]bool{}
	for k, v := range full {
		hidden[k] = v
	}
	delete(hidden, toolcontract.ReachCommandExternalExecSelector)
	return names, full, hidden
}

// externalExec returns the effect requirement that compiles to the external
// exec axis, from the catalog's own vocabulary.
func externalExec(language toolcontract.LanguageCatalog) string {
	for _, spec := range language.Commands {
		for _, effect := range spec.Effects {
			for _, requirement := range effect.Requires {
				if isExternalExec(requirement) {
					return requirement
				}
			}
		}
	}
	return ""
}

func isExternalExec(requirement string) bool {
	effects, err := toolcontract.EffectRequirement{Mode: "probe", Requires: []string{requirement}}.CommandEffects(nil)
	external, _ := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	return err == nil && effects&external != 0
}

// withCommands returns language with its commands and their effects copied.
func withCommands(language toolcontract.LanguageCatalog) toolcontract.LanguageCatalog {
	language.Commands = slices.Clone(language.Commands)
	for i := range language.Commands {
		language.Commands[i].Effects = slices.Clone(language.Commands[i].Effects)
	}
	return language
}

// withRequirement adds requirement to every mode of every non-selector command.
func withRequirement(language toolcontract.LanguageCatalog, requirement string) toolcontract.LanguageCatalog {
	out := withCommands(language)
	for i := range out.Commands {
		if out.Commands[i].ProgramSelector {
			continue
		}
		for j := range out.Commands[i].Effects {
			out.Commands[i].Effects[j].Requires = append(slices.Clone(out.Commands[i].Effects[j].Requires), requirement)
		}
	}
	return out
}
