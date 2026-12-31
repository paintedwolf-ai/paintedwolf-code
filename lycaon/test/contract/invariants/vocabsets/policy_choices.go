package vocabsets

import "github.com/lycaon/lycaon/test/contract/invariants"

func scannerChoices() []invariants.Exemption {
	const gate = "lycaon/config/runtime/scanners/gates.yaml"
	return []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: copyIdentity(gate, "/gates/proactive_categories", "sequence", "ScanCategory", []string{"secret", "security"}), Reason: "Proactive gate policy is configurable independently of an empty interactive request."},
		{Call: "check", Finding: "violation", Key: copyIdentity(gate, "/gates/agent_budget/prioritize", "sequence", "ScanGuidanceSeverity", []string{"error", "warning"}), Reason: "The configured order determines which hints survive the budget, independently of the severity vocabulary."},
		{Call: "check", Finding: "violation", Key: copyIdentity("lycaon/internal/conditions/scan_domain.go", "proactiveCategories", "slice", "ScanCategory", []string{"secret", "security"}), Reason: "The condition fallback applies only when the host has no proactive gate configuration."},
	}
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
		choices = append(choices, invariants.Exemption{Call: "check", Finding: "violation", Key: copyIdentity(file, row.name, "array", "FormatTool", row.members), Reason: "Language-specific line-width precedence selects among configured formatters. The language catalog independently verifies tie breaking and nearer overrides."})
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
		rows = append(rows, invariants.Exemption{Call: "check", Finding: "violation", Key: copyIdentity(file, location, "sequence", domain, invariants.SortedMembers(members)), Reason: reason})
	}
	add("lycaon/config/oar-portable-pack/read-outside-scope.yaml", "/selector/tools", "evidence-kinds", "The portable example limits attempts by tool name independently of host evidence types.", "read", "grep")
	add(platform+"shared/intake/change_size/question.yaml", "/options", "CompletionReportAskEffort", "Intake asks for the size of a change, independent of the estimated effort to act on a completion report.", "small", "medium", "large")
	add(platform+"tools/native-operations.yaml", "/execution_capabilities/http_request", "ConsequenceCode", "This network operation declares the capabilities it can request. Consequence codes also describe unrelated decisions.", "direct_ip", "loopback_connect")
	add(platform+"tools/native-operations.yaml", "/execution_capabilities/http_request", "ApprovalTargetKind", "This network operation declares execution capabilities independently of reviewed approval target kinds.", "direct_ip", "loopback_connect")
	add(platform+"tools/schemas/complete_leg.yaml", "/schema/properties/findings/items/properties/severity/enum", "FindingLevel", "Only vulnerability claims carry a severity band. A scanner finding has a separate scale with critical and informational levels.", "low", "medium", "high")
	add(platform+"host/coordinator-surfaces.yaml", "/workflow_compose/floor", "tool-names", "These are minimum tools for the compose turn. Adding a registered tool should not implicitly offer it.", "ask_user", "recall", "state_start", "workflow_catalog_summaries", "workflow_compose", "workflow_compose_from_template", "workflow_persist")
	add(platform+"policy/WORKER_MESSAGE_TOO_LARGE.yaml", "/selector/tools", "tool-names", "These are the two calls whose messages share one size limit. Another messaging tool states its own limit.", "instruct_worker", "message_coordinator")
	const persona = root + "security-survey/agents/prompts/_persona-contract.yaml"
	add(persona, "/agents/security-reviewer/delta/process/0/variants/0/tools", "tool-names", "The security reviewer can consult an existing scan when the scan tools are available.", "scan_query", "scan_summary")
	add(persona, "/agents/security-reviewer/delta/process/1/variants/0/tools", "tool-names", "This process variant is conditional on access to both repository inspection tools.", "summarize", "survey_repo")
	add(root+"scan-guidance/host/next-steps/SCAN_QUERY_ACCOUNTING_INACTIVE.yaml", "/mentions", "tool-names", "This next-step guidance specifically mentions scan_query and scan_summary, independent of the full registered tool catalog.", "scan_query", "scan_summary")
	add(platform+"host/next-steps/PYTHON_PATH_OUTSIDE_FOLDERS.yaml", "/mentions", "evidence-kinds", "This next-step guidance names the command and read tools independently of host evidence kinds.", "command", "read")
	add(root+"implement/agents/prompts/_persona-contract.yaml", "/agents/implementer/delta/process/2/variants/0/tools", "ApprovalSecretSurface", "This persona variant gates on web tool availability, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	add(root+"web-research/agents/prompts/_persona-contract.yaml", "/agents/web-researcher/delta/process/0/variants/0/tools", "ApprovalSecretSurface", "This persona variant gates on web tool availability, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	add(root+"web-research/host/next-steps/WEB_SEARCH_DISABLED.yaml", "/mentions", "ApprovalSecretSurface", "This next-step guidance names web tools, independent of outbound secret-screening surfaces.", "fetch_url", "web_search")
	add(root+"security/host/detection-action-semantics.yaml", "/mappings/37/target_scopes", "GitRefKind", "Detection action semantics name remote rewrite target scopes independently of the git_refs relation kind vocabulary.", "branch", "tag")
	add(platform+"tools/record-relations.yaml", "/relations/path_reservations/write/operations/1/released_tools", "tool-names", "This operation declares the two released v1.0.2 reservation-release tools it replaces, independent of the full registered tool catalog.", "handoff_release", "handoff_release_all")
	return rows
}
