package vocabsets

import (
	"fmt"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func scannerChoices() []invariants.Exemption {
	const gate = "lycaon/config/runtime/scanners/gates.yaml"
	choices := []invariants.Exemption{
		{Key: copyIdentity(gate, "/gates/proactive_categories", "ScanCategory", []string{"secret", "security"}), Reason: "Proactive gate policy is configurable independently of an empty interactive request."},
		{Key: copyIdentity(gate, "/gates/agent_budget/prioritize", "ScanGuidanceSeverity", []string{"error", "warning"}), Reason: "The configured order determines which hints survive the budget, independently of the severity vocabulary."},
		{Key: copyIdentity("lycaon/internal/conditions/scan_domain.go", "", "ScanCategory", []string{"secret", "security"}), Reason: "The condition fallback applies only when the host has no proactive gate configuration."},
	}
	// Each shipped scanner advertises its own coverage. Moving a scanner or
	// changing a category requires rechecking the corresponding catalog row.
	const runtime = "lycaon/config/runtime/scanners/scanners.yaml"
	const external = "lycaon/config/packs/painted-wolf/security/host/scanner-catalog.yaml"
	for _, catalog := range []struct {
		file  string
		slots []string
	}{
		{runtime, []string{"sca", "secret", "sast"}},
		{external, []string{"sca", "sca", "sca", "sast", "sast", "sast", "secret", "secret"}},
	} {
		for index, slot := range catalog.slots {
			choices = append(choices, invariants.Exemption{
				Key:    copyIdentity(catalog.file, fmt.Sprintf("/scanners/%d/categories", index), "ScanCategory", []string{slot, "security"}),
				Reason: "The primary slot and generic security tag are coverage claims for this scanner. The catalog validates its primary category.",
			})
		}
	}
	return choices
}

func formatterPriorities() []invariants.Exemption {
	const file = "lycaon-den/src/components/source/editor/codemirror-lang.ts"
	var choices []invariants.Exemption
	for _, row := range []struct {
		name    string
		members []string
	}{
		{"WEB_FORMATTERS", []string{"biome", "dprint", "prettier"}},
		{"MARKUP_FORMATTERS", []string{"dprint", "prettier"}},
		{"PYTHON_FORMATTERS", []string{"black", "ruff"}},
		{"JAVA_FORMATTERS", []string{"checkstyle", "clang_format"}},
		{"PHP_FORMATTERS", []string{"phpcs", "prettier"}},
		{"SOLIDITY_FORMATTERS", []string{"foundry", "prettier"}},
		{"TOML_FORMATTERS", []string{"dprint", "taplo"}},
	} {
		choices = append(choices, invariants.Exemption{Key: copyIdentity(file, row.name, "FormatTool", row.members), Reason: "Language-specific line-width precedence selects among configured formatters. The language catalog independently verifies tie breaking and nearer overrides."})
	}
	return choices
}
