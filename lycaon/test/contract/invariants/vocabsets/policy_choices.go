package vocabsets

import (
	"fmt"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func scannerChoices() []invariants.Exemption {
	const gate = "lycaon/config/runtime/scanners/gates.yaml"
	choices := []invariants.Exemption{
		{Key: copyIdentity(gate, "/gates/proactive_categories", "sequence", "ScanCategory", []string{"secret", "security"}), Reason: "Proactive gate policy is configurable independently of an empty interactive request."},
		{Key: copyIdentity(gate, "/gates/agent_budget/prioritize", "sequence", "ScanGuidanceSeverity", []string{"error", "warning"}), Reason: "The configured order determines which hints survive the budget, independently of the severity vocabulary."},
		{Key: copyIdentity("lycaon/internal/conditions/scan_domain.go", "proactiveCategories", "slice", "ScanCategory", []string{"secret", "security"}), Reason: "The condition fallback applies only when the host has no proactive gate configuration."},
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
				Key:    copyIdentity(catalog.file, fmt.Sprintf("/scanners/%d/categories", index), "sequence", "ScanCategory", []string{slot, "security"}),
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
		choices = append(choices, invariants.Exemption{Key: copyIdentity(file, row.name, "array", "FormatTool", row.members), Reason: "Language-specific line-width precedence selects among configured formatters. The language catalog independently verifies tie breaking and nearer overrides."})
	}
	return choices
}

// Configuration choices are tied to the setting that makes the choice.
// Even within a single catalog, a second selector needs its own review.
func independentConfiguration() []invariants.Exemption {
	const root = "lycaon/config/packs/painted-wolf/"
	const platform = root + "platform/"
	var rows []invariants.Exemption
	add := func(file, location, domain, reason string, members ...string) {
		rows = append(rows, invariants.Exemption{Key: copyIdentity(file, location, "sequence", domain, invariants.SortedMembers(members)), Reason: reason})
	}
	add("lycaon/config/oar-portable-pack/read-outside-scope.yaml", "/selector/tools", "evidence-kinds", "The portable example limits attempts by tool name independently of host evidence types.", "read", "grep")
	add(platform+"shared/intake/change_size/question.yaml", "/options", "CompletionReportAskEffort", "Intake asks for the size of a change, independent of the estimated effort to act on a completion report.", "small", "medium", "large")
	add(platform+"tools/native-operations.yaml", "/execution_capabilities/http_request", "ConsequenceCode", "This network operation declares the capabilities it can request. Consequence codes also describe unrelated decisions.", "direct_ip", "loopback_connect")
	add(platform+"tools/native-operations.yaml", "/execution_capabilities/http_request", "ApprovalTargetKind", "This network operation declares execution capabilities independently of reviewed approval target kinds.", "direct_ip", "loopback_connect")
	add(platform+"tools/schemas/complete_leg.yaml", "/schema/properties/findings/items/properties/severity/enum", "FindingLevel", "Only vulnerability claims carry a severity band. A scanner finding has a separate scale with critical and informational levels.", "low", "medium", "high")
	for _, index := range []int{4, 5, 6, 23, 24, 25, 26, 30} {
		efforts := []string{"low", "medium", "high"}
		if index == 30 {
			efforts = []string{"low", "high"}
		}
		add(platform+"host/providers.yaml", fmt.Sprintf("/model_thinking/%d/controls/efforts", index), "FindingLevel", "Each model advertises its supported reasoning settings independently of scanner findings.", efforts...)
	}
	add(platform+"host/coordinator-surfaces.yaml", "/workflow_compose/floor", "tool-names", "These are minimum tools for the compose turn. Adding a registered tool should not implicitly offer it.", "ask_user", "recall", "state_start", "workflow_catalog_summaries", "workflow_compose", "workflow_compose_from_template", "workflow_persist")
	const persona = root + "security-survey/agents/prompts/_persona-contract.yaml"
	add(persona, "/agents/security-reviewer/delta/process/0/variants/0/tools", "tool-names", "The security reviewer can consult an existing scan when the scan tools are available.", "scan_query", "scan_summary")
	add(persona, "/agents/security-reviewer/delta/process/1/variants/0/tools", "tool-names", "This process variant is conditional on access to both repository inspection tools.", "summarize", "survey_repo")
	add(root+"scan-guidance/host/next-steps/SCAN_QUERY_ACCOUNTING_INACTIVE.yaml", "/mentions", "tool-names", "This next-step guidance specifically mentions scan_query and scan_summary, independent of the full registered tool catalog.", "scan_query", "scan_summary")
	add(platform+"host/next-steps/PYTHON_PATH_OUTSIDE_FOLDERS.yaml", "/mentions", "evidence-kinds", "This next-step guidance names the command and read tools independently of host evidence kinds.", "command", "read")
	add(root+"implement/agents/prompts/_persona-contract.yaml", "/agents/implementer/delta/process/2/variants/0/tools", "ApprovalSecretSurface", "This persona variant gates on web tool availability, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	add(root+"web-research/agents/prompts/_persona-contract.yaml", "/agents/web-researcher/delta/process/0/variants/0/tools", "ApprovalSecretSurface", "This persona variant gates on web tool availability, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	add(root+"web-research/host/next-steps/WEB_SEARCH_DISABLED.yaml", "/mentions", "ApprovalSecretSurface", "This next-step guidance names web tools, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	const exclusions = "lycaon/config/runtime/model-role-exclusions.yaml"
	for i, providers := range [][]string{
		{"openai", "anthropic", "azure", "gemini", "vertex-express", "vertex", "fireworks", "deepinfra", "together", "bedrock", "openrouter", "cloudflare-workers-ai", "scaleway", "mistral", "cerebras", "doubleword"},
		{"openai", "azure", "gemini", "vertex-express", "vertex", "fireworks", "deepinfra", "together", "bedrock", "openrouter", "cloudflare-workers-ai", "scaleway", "mistral", "cerebras", "doubleword"},
		{"openai", "azure"}, {"gemini", "vertex-express", "vertex"},
	} {
		add(exclusions, fmt.Sprintf("/rules/%d/providers", i), "provider-kinds", "This interface exclusion is scoped to providers with catalog evidence. It must not automatically exclude every provider.", providers...)
	}
	return rows
}
