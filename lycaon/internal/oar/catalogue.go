package oar

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// FactTier classifies a fact for portability.
type FactTier string

const (
	FactTierCore     FactTier = "core"     // every conforming host provides these
	FactTierStandard FactTier = "standard" // hosts implementing a named profile
	FactTierHost     FactTier = "host"     // published under the host namespace
)

// factDecl is one typed fact in the closed environment.
type factDecl struct {
	name    string
	typ     oarcore.FactType
	tier    FactTier
	profile string // standard profile name; empty unless tier is standard
}

// factDecls is the closed fact set in documentation order.
var factDecls = []factDecl{
	// The counts the engine maintains per session ([OAR-FIRE-10]).
	{"fire_count", oarcore.TypeInt, FactTierCore, ""},
	{"breaker_count", oarcore.TypeInt, FactTierCore, ""},
	{"same_code_reject_run", oarcore.TypeInt, FactTierCore, ""},
	{"same_call_run", oarcore.TypeInt, FactTierCore, ""},

	{"anchor", oarcore.TypeString, FactTierHost, ""},
	{"credential_decisions", oarcore.TypeInt, FactTierHost, ""},
	{"tool_profile", oarcore.TypeString, FactTierHost, ""},
	{"principal", oarcore.TypeString, FactTierHost, ""},
	{"principal_roles", oarcore.TypeListString, FactTierHost, ""},
	{"content_length", oarcore.TypeInt, FactTierHost, ""},
	{"content_roles", oarcore.TypeListString, FactTierHost, ""},
	{"content_origins", oarcore.TypeListString, FactTierHost, ""},
	{"content_authorities", oarcore.TypeListString, FactTierHost, ""},
	{"content_trust_tiers", oarcore.TypeListString, FactTierHost, ""},
	{"content_sources", oarcore.TypeListString, FactTierHost, ""},
	{"content_segment_count", oarcore.TypeInt, FactTierHost, ""},
	{"content_contains_untrusted", oarcore.TypeBool, FactTierHost, ""},

	{"tool", oarcore.TypeString, FactTierCore, ""},
	{"tool_args", oarcore.TypeMap, FactTierCore, ""},
	{"native_operation", oarcore.TypeString, FactTierHost, ""},
	{"operation", oarcore.TypeString, FactTierHost, ""},
	{"command_form", oarcore.TypeString, FactTierHost, ""},
	{"command_operation_reachable", oarcore.TypeBool, FactTierHost, ""},
	{"command_external_reachable", oarcore.TypeBool, FactTierHost, ""},
	{"admitted_command_forms", oarcore.TypeListString, FactTierHost, ""},
	{"syntax_override_commands", oarcore.TypeString, FactTierHost, ""},
	{"command_surface", oarcore.TypeBool, FactTierHost, ""},
	{"response_tools_callable", oarcore.TypeBool, FactTierHost, ""},
	{"response_structured_output", oarcore.TypeBool, FactTierHost, ""},
	{"unpublished_tool_text_pending", oarcore.TypeBool, FactTierHost, ""},
	{"mid_turn_citations_required", oarcore.TypeBool, FactTierHost, ""},
	{"mid_turn_citation_attempted", oarcore.TypeBool, FactTierHost, ""},
	{"mid_turn_evidence_unreadable", oarcore.TypeBool, FactTierHost, ""},
	{"last_assistant", oarcore.TypeString, FactTierHost, ""},
	{"turn_tools", oarcore.TypeListString, FactTierHost, ""},
	{"session_posture", oarcore.TypeString, FactTierHost, ""},
	{"session_mode", oarcore.TypeString, FactTierHost, ""},
	{"ask_worker_writes", oarcore.TypeBool, FactTierHost, ""},
	{"surface", oarcore.TypeString, FactTierHost, ""},
	{"session_role", oarcore.TypeString, FactTierHost, ""},
	{"phase", oarcore.TypeString, FactTierHost, ""},
	{"workers_idle", oarcore.TypeBool, FactTierHost, ""},
	{"worker_spawn_blocked", oarcore.TypeBool, FactTierHost, ""},
	{"active_worker_count", oarcore.TypeInt, FactTierHost, ""},
	{"pending_overlay_promote", oarcore.TypeBool, FactTierHost, ""},
	{"surface_may_finish", oarcore.TypeBool, FactTierHost, ""},
	{"is_host_cycle_turn", oarcore.TypeBool, FactTierHost, ""},
	{"batch_phase", oarcore.TypeString, FactTierHost, ""},
	{"batch_closed", oarcore.TypeBool, FactTierHost, ""},
	{"progress_open_items", oarcore.TypeInt, FactTierHost, ""},
	{"progress_has_one_open_item", oarcore.TypeBool, FactTierHost, ""},
	{"progress_has_open_steps", oarcore.TypeBool, FactTierHost, ""},
	{"closeout_has_answer", oarcore.TypeBool, FactTierHost, ""},
	{"closeout_only_repair_directives", oarcore.TypeBool, FactTierHost, ""},
	{"task_envelope_echo", oarcore.TypeBool, FactTierHost, ""},
	{"closeout_surface", oarcore.TypeBool, FactTierHost, ""},
	{"progress_reconcile_needed", oarcore.TypeBool, FactTierHost, ""},
	{"verify_required", oarcore.TypeBool, FactTierHost, ""},
	{"verifier_pass", oarcore.TypeBool, FactTierHost, ""},
	{"synthesis_wrapup_tool_forbidden", oarcore.TypeBool, FactTierHost, ""},
	{"progress_closure_armed", oarcore.TypeBool, FactTierHost, ""},
	{"progress_gated_tool", oarcore.TypeBool, FactTierHost, ""},
	{"progress_missing", oarcore.TypeBool, FactTierHost, ""},
	{"review_loop_active", oarcore.TypeBool, FactTierHost, ""},
	{"path_is_worker_branch", oarcore.TypeBool, FactTierHost, ""},
	{"verify_has_command", oarcore.TypeBool, FactTierHost, ""},
	{"verify_declared", oarcore.TypeBool, FactTierHost, ""},
	{"pending_user_input", oarcore.TypeBool, FactTierHost, ""},
	{"stub_valid", oarcore.TypeBool, FactTierHost, ""},
	{"pattern_parse_ok", oarcore.TypeBool, FactTierHost, ""},
	{"arg_validation_errors", oarcore.TypeListString, FactTierHost, ""},
	{"arg_validation_reason", oarcore.TypeString, FactTierHost, ""},
	{"arg_validation_field", oarcore.TypeString, FactTierHost, ""},
	{"action_host_resource_denials", oarcore.TypeListString, FactTierHost, ""},
	{"confine_applied", oarcore.TypeBool, FactTierHost, ""},
	{"network_mode", oarcore.TypeString, FactTierHost, ""},
	{"denial_subject", oarcore.TypeString, FactTierHost, ""},
	{"confine_signals", oarcore.TypeListString, FactTierHost, ""},
	{"failed_stages", oarcore.TypeListString, FactTierHost, ""},
	{"process_running", oarcore.TypeBool, FactTierHost, ""},
	{"settled_processes", oarcore.TypeInt, FactTierHost, ""},
	{"git_transport_cause", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_stage", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_destination", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_port", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_loopback_retryable", oarcore.TypeBool, FactTierHost, ""},
	{"git_transport_policy_reason", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_error_class", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_command", oarcore.TypeString, FactTierHost, ""},
	{"git_transport_exit_code", oarcore.TypeInt, FactTierHost, ""},
	{"completed_stages", oarcore.TypeListString, FactTierHost, ""},
	{"gh_credential_store_refused", oarcore.TypeBool, FactTierHost, ""},
	{"ssh_failure_cause", oarcore.TypeString, FactTierHost, ""},
	{"ssh_stage", oarcore.TypeString, FactTierHost, ""},
	{"ssh_destination", oarcore.TypeString, FactTierHost, ""},
	{"ssh_trust_path", oarcore.TypeString, FactTierHost, ""},
	{"ssh_agent_socket", oarcore.TypeString, FactTierHost, ""},
	{"ssh_probed_paths", oarcore.TypeListString, FactTierHost, ""},
	{"ssh_client_is_native_git", oarcore.TypeBool, FactTierHost, ""},
	{"ordinary_write_paths", oarcore.TypeListString, FactTierHost, ""},
	{"ordinary_write_grants", oarcore.TypeListString, FactTierHost, ""},
	{"refused_write_paths", oarcore.TypeListString, FactTierHost, ""},
	{"refused_write_grants", oarcore.TypeListString, FactTierHost, ""},
	{"refused_read_paths", oarcore.TypeListString, FactTierHost, ""},
	{"optional_read_paths", oarcore.TypeListString, FactTierHost, ""},
	{"refused_read_grants", oarcore.TypeListString, FactTierHost, ""},
	{"refused_multiple_read_grants", oarcore.TypeBool, FactTierHost, ""},
	{"refused_credential_store_paths", oarcore.TypeListString, FactTierHost, ""},
	{"receiving_tool_summarize", oarcore.TypeBool, FactTierHost, ""},
	{"refused_terminal_read_paths", oarcore.TypeListString, FactTierHost, ""},
	{"refused_terminal_write_paths", oarcore.TypeListString, FactTierHost, ""},
	{"socket_path_references", oarcore.TypeString, FactTierHost, ""},
	{"socket_url_references", oarcore.TypeString, FactTierHost, ""},
	{"refused_socket_paths", oarcore.TypeListString, FactTierHost, ""},
	{"own_socket_reference_available", oarcore.TypeBool, FactTierHost, ""},
	{"refused_own_socket_paths", oarcore.TypeListString, FactTierHost, ""},
	{"own_socket_path_references", oarcore.TypeString, FactTierHost, ""},
	{"own_socket_url_references", oarcore.TypeString, FactTierHost, ""},
	{"refused_socket_host_resources", oarcore.TypeListString, FactTierHost, ""},
	{"refused_connect_ports", oarcore.TypeListString, FactTierHost, ""},
	{"refused_listen_ports", oarcore.TypeListString, FactTierHost, ""},
	{"refused_signals", oarcore.TypeListString, FactTierHost, ""},
	{"unsandboxed_refusals", oarcore.TypeListString, FactTierHost, ""},
	{"worktree_stale_paths", oarcore.TypeListString, FactTierHost, ""},
	{"worktree_leftover_paths", oarcore.TypeListString, FactTierHost, ""},
	{"worktree_conflict_paths", oarcore.TypeListString, FactTierHost, ""},
	{"tool_is_state", oarcore.TypeBool, FactTierHost, ""},
	{"tool_is_delegation", oarcore.TypeBool, FactTierHost, ""},
	{"tool_is_python", oarcore.TypeBool, FactTierHost, ""},
	{"tool_is_program", oarcore.TypeBool, FactTierHost, ""},
	{"tool_is_task", oarcore.TypeBool, FactTierHost, ""},
	{"tool_payload_chunkable", oarcore.TypeBool, FactTierHost, ""},
	{"tool_is_handoff", oarcore.TypeBool, FactTierHost, ""},
	{"unobserved_cited_paths", oarcore.TypeListString, FactTierHost, ""},
	{"unobserved_cited_urls", oarcore.TypeListString, FactTierHost, ""},
	{"unobserved_cited_handles", oarcore.TypeListString, FactTierHost, ""},
	{"claims_completion", oarcore.TypeBool, FactTierHost, ""},
	{"has_matching_ledger_job", oarcore.TypeBool, FactTierHost, ""},
	{"worker_summary_present", oarcore.TypeBool, FactTierHost, ""},
	{"worker_artifact_present", oarcore.TypeBool, FactTierHost, ""},
	{"worker_artifact_measured", oarcore.TypeBool, FactTierHost, ""},
	{"repeat_count", oarcore.TypeInt, FactTierHost, ""},
	{"fruitless_search_run", oarcore.TypeInt, FactTierHost, ""},
	{"repeated_rejection_code", oarcore.TypeString, FactTierHost, ""},
	{"code_reject_responses", oarcore.TypeInt, FactTierHost, ""},
	{"deferred_unactivated", oarcore.TypeInt, FactTierHost, ""},
	{"worker_attempted_mutation", oarcore.TypeBool, FactTierHost, ""},
	{"batch_ready_ignoring_progress", oarcore.TypeBool, FactTierHost, ""},
	{"synthesis_delay_count", oarcore.TypeInt, FactTierHost, ""},
	{"review_verdict_gate_open", oarcore.TypeBool, FactTierHost, ""},
	{"verdict_delay_count", oarcore.TypeInt, FactTierHost, ""},
	{"closeout_gates_open", oarcore.TypeBool, FactTierHost, ""},
	{"closeout_gate_open_leaves", oarcore.TypeString, FactTierHost, ""},
	{"workflow_report_phase_pending", oarcore.TypeBool, FactTierHost, ""},
	{"phase_obligation_pending", oarcore.TypeBool, FactTierHost, ""},
	{"phase_obligation_kinds", oarcore.TypeString, FactTierHost, ""},
	{"scope_mode", oarcore.TypeString, FactTierHost, ""},
	{"profile_mutation_capable", oarcore.TypeBool, FactTierHost, ""},
	{"base_overlay_id", oarcore.TypeString, FactTierHost, ""},
	{"base_overlay_resolves", oarcore.TypeBool, FactTierHost, ""},
	{"base_overlay_checked", oarcore.TypeBool, FactTierHost, ""},
	{"base_overlay_pending", oarcore.TypeBool, FactTierHost, ""},
	{"active_read_count", oarcore.TypeInt, FactTierHost, ""},
	{"active_write_count", oarcore.TypeInt, FactTierHost, ""},
	{"max_workers", oarcore.TypeInt, FactTierHost, ""},
	{"max_read_workers", oarcore.TypeInt, FactTierHost, ""},
	{"max_write_workers", oarcore.TypeInt, FactTierHost, ""},
	{"citation_unverifiable", oarcore.TypeBool, FactTierHost, ""},
	{"scout_survey_evidence_present", oarcore.TypeBool, FactTierHost, ""},
	{"surface_claim_ungrounded", oarcore.TypeBool, FactTierHost, ""},
	{"page_measure_ungrounded", oarcore.TypeBool, FactTierHost, ""},
	{"agent_is_scout", oarcore.TypeBool, FactTierHost, ""},
	{"agent_is_implementer", oarcore.TypeBool, FactTierHost, ""},
	{"profile_surveys_project_tree", oarcore.TypeBool, FactTierHost, ""},
	{"ask_user_secret_allowed", oarcore.TypeBool, FactTierHost, ""},
	{"ask_user_loadable_without_schema", oarcore.TypeBool, FactTierHost, ""},
	{"task_callable", oarcore.TypeBool, FactTierHost, ""},
	{"surface_snapshot_handles", oarcore.TypeListString, FactTierHost, ""},
	{"repo_known_empty", oarcore.TypeBool, FactTierHost, ""},
	{"last_audit_ungrounded", oarcore.TypeBool, FactTierHost, ""},
	{"grounding_escalated", oarcore.TypeBool, FactTierHost, ""},
	{"command_not_argv", oarcore.TypeBool, FactTierHost, ""},
	{"is_directory", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileFilesystem},
	{"not_found", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileFilesystem},
	{"path_outside_scope", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileFilesystem},
	{"path_denied", oarcore.TypeBool, FactTierHost, ""},
	{"bulk_denied", oarcore.TypeBool, FactTierHost, ""},
	{"binary_denied", oarcore.TypeBool, FactTierHost, ""},
	{"mode_denied", oarcore.TypeBool, FactTierHost, ""},
	{"path_escape", oarcore.TypeBool, FactTierHost, ""},
	{"beyond_eof", oarcore.TypeBool, FactTierHost, ""},
	{"not_running", oarcore.TypeBool, FactTierHost, ""},
	{"unsupported", oarcore.TypeBool, FactTierHost, ""},
	{"resource_limit", oarcore.TypeBool, FactTierHost, ""},
	{"conflict", oarcore.TypeBool, FactTierHost, ""},
	{"path_required", oarcore.TypeBool, FactTierHost, ""},
	{"id_required", oarcore.TypeBool, FactTierHost, ""},
	{"policy_denied", oarcore.TypeBool, FactTierHost, ""},
	{"unknown_target", oarcore.TypeBool, FactTierHost, ""},
	{"missing", oarcore.TypeBool, FactTierHost, ""},
	{"forbidden", oarcore.TypeBool, FactTierHost, ""},
	{"selector_empty", oarcore.TypeBool, FactTierHost, ""},
	{"selector_ambiguous", oarcore.TypeBool, FactTierHost, ""},
	{"reject_observation", oarcore.TypeString, FactTierHost, ""},
	{"rejection_code", oarcore.TypeString, FactTierHost, ""},
	{"prompt_injection_score", oarcore.TypeDouble, FactTierStandard, oarcopy.ProfileContentSafety},
	{"jailbreak_score", oarcore.TypeDouble, FactTierStandard, oarcopy.ProfileContentSafety},
	{"pii_entities", oarcore.TypeListMap, FactTierStandard, oarcopy.ProfileContentSafety},
	{"secret_matches", oarcore.TypeListMap, FactTierStandard, oarcopy.ProfileContentSafety},
	{"mcp_server_id", oarcore.TypeString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_tool_name", oarcore.TypeString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_qualified_tool", oarcore.TypeString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_server_configured", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_server_enabled", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_configured_servers", oarcore.TypeListString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_enabled_servers", oarcore.TypeListString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_call_ok", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_error_code", oarcore.TypeString, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_schema_matched", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileMCP},
	{"mcp_result", oarcore.TypeMap, FactTierStandard, oarcopy.ProfileMCP},
	{"credential_length", oarcore.TypeInt, FactTierHost, ""},
	{"credential_distinct_words", oarcore.TypeInt, FactTierHost, ""},
	{"credential_longest_run", oarcore.TypeInt, FactTierHost, ""},
	{"credential_run_classes", oarcore.TypeInt, FactTierHost, ""},
	{"credential_fingerprint", oarcore.TypeString, FactTierHost, ""},
	{"credential_harvested", oarcore.TypeBool, FactTierHost, ""},
	{"credential_ignored", oarcore.TypeBool, FactTierHost, ""},
	{"editorconfig_mismatch", oarcore.TypeBool, FactTierHost, ""},
	{"git_no_repository_on_write_leg", oarcore.TypeBool, FactTierHost, ""},
	{"syntax_check_overridden", oarcore.TypeBool, FactTierHost, ""},
	{"source_analysis_unavailable", oarcore.TypeBool, FactTierHost, ""},
	{"http_request_web_page", oarcore.TypeBool, FactTierHost, ""},
	{"http_request_loopback_other_session", oarcore.TypeBool, FactTierHost, ""},
	{"reproduced_source_lines", oarcore.TypeInt, FactTierHost, ""},
	{"reproduced_source_file_lines", oarcore.TypeInt, FactTierHost, ""},
	{"reproduced_source_path", oarcore.TypeString, FactTierHost, ""},
	{"reproduced_source_start_line", oarcore.TypeInt, FactTierHost, ""},
	{"reproduced_source_end_line", oarcore.TypeInt, FactTierHost, ""},
	{"source_nav_policy", oarcore.TypeString, FactTierHost, ""},
	{"source_nav_variant", oarcore.TypeString, FactTierHost, ""},
	{"source_nav_summary", oarcore.TypeString, FactTierHost, ""},
	{"source_nav_path", oarcore.TypeString, FactTierHost, ""},
	{"source_nav_pointer", oarcore.TypeString, FactTierHost, ""},
}

// observationFn is one parameterized observation function.
type observationFn struct {
	name    string
	ret     oarcore.FactType
	tier    FactTier
	profile string // standard profile name; empty unless tier is standard
	bind    func(h *evalHolder, s string) (any, error)
}

var observationFns = []observationFn{
	// Another rule's counters, named by id in the reading rule's namespace
	// ([OAR-FIRE-6]).
	{"fire_count_of", oarcore.TypeInt, FactTierCore, "", func(h *evalHolder, s string) (any, error) {
		return h.counterOf(s, CounterFire), nil
	}},
	{"breaker_count_of", oarcore.TypeInt, FactTierCore, "", func(h *evalHolder, s string) (any, error) {
		return h.counterOf(s, CounterBreaker), nil
	}},
	// Typed accessors expose heterogeneous tool arguments.
	{"tool_arg_string", oarcore.TypeString, FactTierHost, "", func(h *evalHolder, s string) (any, error) {
		return EvalToolArgString(h.get(), s), nil
	}},
	{"tool_arg_int", oarcore.TypeInt, FactTierHost, "", func(h *evalHolder, s string) (any, error) {
		return EvalToolArgInt(h.get(), s), nil
	}},
	{"tool_arg_bool", oarcore.TypeBool, FactTierHost, "", func(h *evalHolder, s string) (any, error) {
		return EvalToolArgBool(h.get(), s), nil
	}},
	// The members of mcp_result that selection cannot type.
	{"mcp_field_bool", oarcore.TypeBool, FactTierStandard, oarcopy.ProfileMCP, func(h *evalHolder, s string) (any, error) {
		return mcpMember[bool](h.get(), s)
	}},
	{"mcp_field_int", oarcore.TypeInt, FactTierStandard, oarcopy.ProfileMCP, func(h *evalHolder, s string) (any, error) {
		return mcpMember[int64](h.get(), s)
	}},
}

func factTypeString(t oarcore.FactType) string { return string(t) }

func buildFactTiers() map[string]FactTier {
	out := make(map[string]FactTier, len(factDecls)+len(occurrenceFactDecls)+len(observationFns))
	eachDeclaredFact(func(d factDecl) { out[d.name] = d.tier })
	for _, f := range observationFns {
		out[f.name] = f.tier
	}
	return out
}

// BareFactName strips the host namespace prefix when present.
func BareFactName(published string) string {
	return strings.TrimPrefix(published, oarcopy.HostFactNamespace+".")
}

var standardProfileFacts = oarcopy.StandardProfileFacts()

// StandardProfiles returns the profile names in stable order.
func StandardProfiles() []string {
	out := make([]string, 0, len(standardProfileFacts))
	for name := range standardProfileFacts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
