package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Compiled producer symbols bound to each OAR fact domain.
const (
	InvocationSourceSymbol           = "github.com/lycaon/lycaon/internal/oar.InvocationFacts"
	InvocationRecoverySourceSymbol   = "github.com/lycaon/lycaon/internal/oarcopy.PublishInvocationRecovery"
	SessionSourceSymbol              = "github.com/lycaon/lycaon/internal/oar.SessionFacts"
	ProgressSourceSymbol             = "github.com/lycaon/lycaon/internal/oar.ProgressFacts"
	WorkflowSourceSymbol             = "github.com/lycaon/lycaon/internal/oar.WorkflowFacts"
	WorkersSourceSymbol              = "github.com/lycaon/lycaon/internal/oar.WorkersFacts"
	GroundingSourceSymbol            = "github.com/lycaon/lycaon/internal/oar.GroundingFacts"
	ExecutionSourceSymbol            = "github.com/lycaon/lycaon/internal/oar.ExecutionFacts"
	RefusalsSourceSymbol             = "github.com/lycaon/lycaon/internal/oar.RefusalsFacts"
	SocketReferencesSourceSymbol     = "github.com/lycaon/lycaon/internal/oarcopy.PublishSocketReferences"
	SourceDomainSourceSymbol         = "github.com/lycaon/lycaon/internal/oar.SourceFacts"
	AccessSourceSymbol               = "github.com/lycaon/lycaon/internal/oar.AccessFacts"
	ContentSourceSymbol              = "github.com/lycaon/lycaon/internal/oar.ContentFacts"
	DetectorSourceSymbol             = "github.com/lycaon/lycaon/internal/oar.DetectorRegistry"
	RejectionSourceSymbol            = "github.com/lycaon/lycaon/internal/oar.RejectionFacts"
	MCPSourceSymbol                  = "github.com/lycaon/lycaon/internal/oar.MCPFacts"
	CountersSourceSymbol             = "github.com/lycaon/lycaon/internal/oar.CountersFacts"
	CredentialSourceSymbol           = "github.com/lycaon/lycaon/internal/oar.CredentialFacts"
	RecoveryToolsSourceSymbol        = "github.com/lycaon/lycaon/internal/tools.RegisterRecoveryFacts"
	DiagnosticKnowledgeSourceSymbol  = "github.com/lycaon/lycaon/internal/oarcopy.PublishDiagnosticKnowledge"
	DiagnosticProjectionSourceSymbol = "github.com/lycaon/lycaon/internal/oarcopy.FactsFromData"
)

// DomainBindingProvider supplies typed OAR bindings for one domain during host assembly.
type DomainBindingProvider func(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error)

// toolPropertyFacts are owned by the tool-catalog classification domain and registered
// through its own DomainBindingProvider rather than duplicated here.
var toolPropertyFacts = map[string]bool{
	"paintedwolf.tool_is_state":          true,
	"paintedwolf.tool_is_delegation":     true,
	"paintedwolf.tool_is_python":         true,
	"paintedwolf.tool_is_program":        true,
	"paintedwolf.tool_is_task":           true,
	"paintedwolf.tool_payload_chunkable": true,
	"paintedwolf.tool_is_handoff":        true,
}

// IsExternalToolPropertyFact reports whether name belongs to the tool-property domain.
func IsExternalToolPropertyFact(name string) bool {
	return toolPropertyFacts[name]
}

type domainFactSpec struct {
	name    string
	kind    FactSourceKind
	capture CapturePoint
}

func buildDomainRegistrations(
	env *oarcore.Environment,
	symbol string,
	authority FactAuthority,
	specs []domainFactSpec,
) []BindingRegistration {
	out := make([]BindingRegistration, 0, len(specs))
	for _, spec := range specs {
		decl, ok := env.Facts[spec.name]
		if !ok {
			continue
		}
		capPt := spec.capture
		if capPt == "" {
			capPt = CaptureOccurrence
		}
		out = append(out, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          spec.name,
			FactType:      decl.Type,
			Source:        FactSource{Symbol: symbol, Kind: spec.kind},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       capPt,
			Absence:       AbsenceZeroDefault,
			Authority:     authority,
		})
	}
	return out
}

func hostDomainRegistrations(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error) {
	var regs []BindingRegistration
	regs = append(regs, invocationDomainRegistrations(env)...)
	regs = append(regs, invocationRecoveryRegistrations(env)...)
	regs = append(regs, sessionDomainRegistrations(env)...)
	regs = append(regs, progressDomainRegistrations(env)...)
	regs = append(regs, workflowDomainRegistrations(env)...)
	regs = append(regs, workersDomainRegistrations(env)...)
	regs = append(regs, groundingDomainRegistrations(env)...)
	regs = append(regs, executionDomainRegistrations(env)...)
	regs = append(regs, refusalsDomainRegistrations(env)...)
	regs = append(regs, socketReferenceRegistrations(env)...)
	regs = append(regs, sourceDomainRegistrations(env)...)
	regs = append(regs, accessDomainRegistrations(env)...)
	regs = append(regs, contentAndDetectorRegistrations(env)...)
	regs = append(regs, rejectionAndResponseRegistrations(env)...)
	regs = append(regs, mcpDomainRegistrations(env)...)
	regs = append(regs, hostCounterDomainRegistrations(env)...)
	regs = append(regs, credentialDomainRegistrations(env)...)
	regs = append(regs, recoveryToolsDomainRegistrations(env)...)
	regs = append(regs, diagnosticKnowledgeRegistrations(env)...)
	return regs, nil
}

func invocationDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, InvocationSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "tool", kind: SourceTypedEvent},
		{name: "tool_args", kind: SourceTypedEvent},
		{name: "paintedwolf.pattern_parse_ok", kind: SourceTypedEvent},
		{name: "paintedwolf.arg_validation_errors", kind: SourceTypedEvent},
		{name: "paintedwolf.arg_validation_reason", kind: SourceTypedEvent},
		{name: "paintedwolf.arg_validation_field", kind: SourceTypedEvent},
		{name: "paintedwolf.command_not_argv", kind: SourceTypedEvent},
		{name: "paintedwolf.http_request_web_page", kind: SourceTypedEvent},
		{name: "paintedwolf.http_request_loopback_other_session", kind: SourceTypedEvent},
		{name: "paintedwolf.receiving_tool_summarize", kind: SourcePureDerivation},
		{name: "paintedwolf.native_operation", kind: SourceTypedEvent},
		{name: "paintedwolf.operation", kind: SourcePureDerivation},
		{name: "paintedwolf.command_form", kind: SourcePureDerivation},
	})
}

func invocationRecoveryRegistrations(env *oarcore.Environment) []BindingRegistration {
	specs := []domainFactSpec{
		{name: "paintedwolf.command_surface", kind: SourcePureDerivation},
		{name: "paintedwolf.syntax_override_commands", kind: SourceCatalogProperty},
		{name: "paintedwolf.argument_schema_matches_tool", kind: SourcePureDerivation},
		{name: "paintedwolf.capability_contract_known", kind: SourceCatalogProperty},
		{name: "paintedwolf.capability_request_fields", kind: SourceCatalogProperty},
	}
	for _, field := range toolcontract.CapabilityRequestFields() {
		specs = append(specs,
			domainFactSpec{name: "paintedwolf.supports_" + field, kind: SourceCatalogProperty},
			domainFactSpec{name: "paintedwolf.missing_capability_" + field, kind: SourcePureDerivation},
		)
	}
	return buildDomainRegistrations(env, InvocationRecoverySourceSymbol, AuthorityAuthoritative, specs)
}

func sessionDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, SessionSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.unpublished_tool_text_pending", kind: SourceTypedEvent},
		{name: "paintedwolf.mid_turn_citations_required", kind: SourceTypedEvent},
		{name: "paintedwolf.mid_turn_citation_attempted", kind: SourceTypedEvent},
		{name: "paintedwolf.mid_turn_evidence_unreadable", kind: SourceTypedEvent},
		{name: "paintedwolf.last_assistant", kind: SourceTypedEvent},
		{name: "paintedwolf.turn_tools", kind: SourceTypedEvent},
		{name: "paintedwolf.session_mode", kind: SourceTypedEvent},
		{name: "paintedwolf.surface", kind: SourceTypedEvent},
		{name: "paintedwolf.scratch_available", kind: SourceTypedEvent},
		{name: "paintedwolf.surface_may_finish", kind: SourceTypedEvent},
		{name: "paintedwolf.is_host_cycle_turn", kind: SourceTypedEvent},
		{name: "paintedwolf.closeout_surface", kind: SourceTypedEvent},
		{name: "paintedwolf.pending_user_input", kind: SourceTypedEvent},
		{name: "paintedwolf.stub_valid", kind: SourceTypedEvent},
		{name: "paintedwolf.worker_leg", kind: SourceTypedEvent},
		{name: "paintedwolf.phase", kind: SourceTypedEvent},
	})
}

func progressDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, ProgressSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.progress_open_items", kind: SourceLedgerRecord},
		{name: "paintedwolf.progress_has_one_open_item", kind: SourcePureDerivation},
		{name: "paintedwolf.progress_has_open_steps", kind: SourceLedgerRecord},
		{name: "paintedwolf.progress_reconcile_needed", kind: SourceLedgerRecord},
		{name: "paintedwolf.progress_closure_armed", kind: SourceLedgerRecord},
		{name: "paintedwolf.progress_gated_tool", kind: SourceLedgerRecord},
		{name: "paintedwolf.progress_missing", kind: SourceLedgerRecord},
		{name: "paintedwolf.closeout_has_answer", kind: SourceTypedEvent},
		{name: "paintedwolf.closeout_only_repair_directives", kind: SourceTypedEvent},
		{name: "paintedwolf.task_envelope_echo", kind: SourceTypedEvent},
		{name: "paintedwolf.verify_required", kind: SourceLedgerRecord},
		{name: "paintedwolf.verifier_pass", kind: SourceLedgerRecord},
		{name: "paintedwolf.verify_has_command", kind: SourceLedgerRecord},
		{name: "paintedwolf.verify_declared", kind: SourceLedgerRecord},
	})
}

func workflowDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, WorkflowSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.batch_phase", kind: SourceLedgerRecord},
		{name: "paintedwolf.batch_closed", kind: SourceLedgerRecord},
		{name: "paintedwolf.synthesis_wrapup_tool_forbidden", kind: SourceLedgerRecord},
		{name: "paintedwolf.review_loop_active", kind: SourceLedgerRecord},
		{name: "paintedwolf.batch_ready_ignoring_progress", kind: SourceLedgerRecord},
		{name: "paintedwolf.synthesis_delay_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.review_verdict_gate_open", kind: SourceLedgerRecord},
		{name: "paintedwolf.verdict_delay_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.closeout_gates_open", kind: SourceLedgerRecord},
		{name: "paintedwolf.closeout_gate_open_leaves", kind: SourceLedgerRecord},
		{name: "paintedwolf.workflow_report_phase_pending", kind: SourceLedgerRecord},
		{name: "paintedwolf.phase_obligation_pending", kind: SourceLedgerRecord},
		{name: "paintedwolf.phase_obligation_kinds", kind: SourceLedgerRecord},
	})
}

func workersDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, WorkersSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.ask_worker_writes", kind: SourceLedgerRecord},
		{name: "paintedwolf.workers_idle", kind: SourceLedgerRecord},
		{name: "paintedwolf.worker_spawn_blocked", kind: SourceLedgerRecord},
		{name: "paintedwolf.active_worker_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.pending_overlay_promote", kind: SourceLedgerRecord},
		{name: "paintedwolf.path_is_worker_branch", kind: SourceTypedEvent},
		{name: "paintedwolf.worker_attempted_mutation", kind: SourceTypedEvent},
		{name: "paintedwolf.scope_mode", kind: SourceLedgerRecord},
		{name: "paintedwolf.profile_mutation_capable", kind: SourceCatalogProperty},
		{name: "paintedwolf.base_overlay_id", kind: SourceLedgerRecord},
		{name: "paintedwolf.base_overlay_resolves", kind: SourceLedgerRecord},
		{name: "paintedwolf.base_overlay_checked", kind: SourceLedgerRecord},
		{name: "paintedwolf.base_overlay_pending", kind: SourceLedgerRecord},
		{name: "paintedwolf.active_read_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.active_write_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.max_workers", kind: SourceCatalogProperty},
		{name: "paintedwolf.max_read_workers", kind: SourceCatalogProperty},
		{name: "paintedwolf.max_write_workers", kind: SourceCatalogProperty},
		{name: "paintedwolf.agent_is_scout", kind: SourceCatalogProperty},
		{name: "paintedwolf.agent_is_implementer", kind: SourceCatalogProperty},
	})
}

func groundingDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, GroundingSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.unobserved_cited_paths", kind: SourceLedgerRecord},
		{name: "paintedwolf.unobserved_cited_urls", kind: SourceLedgerRecord},
		{name: "paintedwolf.unobserved_cited_handles", kind: SourceLedgerRecord},
		{name: "paintedwolf.claims_completion", kind: SourceTypedEvent},
		{name: "paintedwolf.has_matching_ledger_job", kind: SourceLedgerRecord},
		{name: "paintedwolf.worker_summary_present", kind: SourceLedgerRecord},
		{name: "paintedwolf.worker_artifact_present", kind: SourceLedgerRecord},
		{name: "paintedwolf.worker_artifact_measured", kind: SourceLedgerRecord},
		{name: "paintedwolf.citation_unverifiable", kind: SourceLedgerRecord},
		{name: "paintedwolf.scout_survey_evidence_present", kind: SourceLedgerRecord},
		{name: "paintedwolf.surface_claim_ungrounded", kind: SourceLedgerRecord},
		{name: "paintedwolf.page_measure_ungrounded", kind: SourceLedgerRecord},
		{name: "paintedwolf.profile_surveys_project_tree", kind: SourceCatalogProperty},
		{name: "paintedwolf.repo_known_empty", kind: SourceLedgerRecord},
		{name: "paintedwolf.last_audit_ungrounded", kind: SourceLedgerRecord},
		{name: "paintedwolf.grounding_escalated", kind: SourceLedgerRecord},
	})
}

func executionDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, ExecutionSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.confine_applied", kind: SourceTypedEvent},
		{name: "paintedwolf.network_mode", kind: SourceTypedEvent},
		{name: "paintedwolf.denial_subject", kind: SourceTypedEvent},
		{name: "paintedwolf.confine_signals", kind: SourceTypedEvent},
		{name: "paintedwolf.failed_stages", kind: SourceTypedEvent},
		{name: "paintedwolf.process_running", kind: SourceTypedEvent},
		{name: "paintedwolf.settled_processes", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_cause", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_stage", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_destination", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_port", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_loopback_retryable", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_policy_reason", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_error_class", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_command", kind: SourceTypedEvent},
		{name: "paintedwolf.git_transport_exit_code", kind: SourceTypedEvent},
		{name: "paintedwolf.completed_stages", kind: SourceTypedEvent},
		{name: "paintedwolf.gh_credential_store_refused", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_failure_cause", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_stage", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_destination", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_trust_path", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_agent_socket", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_probed_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.ssh_client_is_native_git", kind: SourceTypedEvent},
	})
}

func refusalsDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, RefusalsSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.ordinary_write_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.ordinary_write_grants", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_write_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_write_grants", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_read_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.optional_read_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_read_grants", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_multiple_read_grants", kind: SourcePureDerivation},
		{name: "paintedwolf.refused_credential_store_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_terminal_read_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_terminal_write_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_socket_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.own_socket_reference_available", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_own_socket_paths", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_socket_host_resources", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_connect_ports", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_listen_ports", kind: SourceTypedEvent},
		{name: "paintedwolf.refused_signals", kind: SourceTypedEvent},
		{name: "paintedwolf.unsandboxed_refusals", kind: SourceTypedEvent},
	})
}

func socketReferenceRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, SocketReferencesSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.socket_path_references", kind: SourcePureDerivation},
		{name: "paintedwolf.socket_url_references", kind: SourcePureDerivation},
		{name: "paintedwolf.own_socket_path_references", kind: SourcePureDerivation},
		{name: "paintedwolf.own_socket_url_references", kind: SourcePureDerivation},
	})
}

func sourceDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, SourceDomainSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.worktree_stale_paths", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "paintedwolf.worktree_leftover_paths", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "paintedwolf.worktree_conflict_paths", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "paintedwolf.editorconfig_mismatch", kind: SourceTypedEvent},
		{name: "paintedwolf.git_no_repository_on_write_leg", kind: SourceTypedEvent},
		{name: "paintedwolf.source_analysis_unavailable", kind: SourceTypedEvent},
		{name: "paintedwolf.syntax_check_overridden", kind: SourceTypedEvent},
		{name: "paintedwolf.reproduced_source_lines", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.reproduced_source_file_lines", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.reproduced_source_path", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.reproduced_source_start_line", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.reproduced_source_end_line", kind: SourcePureDerivation, capture: CaptureLazy},
	})
}

func accessDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, AccessSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "path_outside_scope", kind: SourcePureDerivation},
		{name: "paintedwolf.action_host_resource_denials", kind: SourceTypedEvent},
	})
}

func contentAndDetectorRegistrations(env *oarcore.Environment) []BindingRegistration {
	regs := buildDomainRegistrations(env, ContentSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.content_length", kind: SourcePureDerivation},
		{name: "paintedwolf.content_roles", kind: SourceTypedEvent},
		{name: "paintedwolf.content_origins", kind: SourceTypedEvent},
		{name: "paintedwolf.content_authorities", kind: SourceTypedEvent},
		{name: "paintedwolf.content_trust_tiers", kind: SourceTypedEvent},
		{name: "paintedwolf.content_sources", kind: SourceTypedEvent},
		{name: "paintedwolf.content_segment_count", kind: SourcePureDerivation},
		{name: "paintedwolf.content_contains_untrusted", kind: SourcePureDerivation},
	})
	if env.Profiles[oarcopy.ProfileContentSafety] {
		detectorSpecs := make([]domainFactSpec, 0, len(detectorFactNames))
		for _, name := range detectorFactNames {
			detectorSpecs = append(detectorSpecs, domainFactSpec{
				name:    name,
				kind:    SourceDetector,
				capture: CaptureDetector,
			})
		}
		regs = append(regs, buildDomainRegistrations(env, DetectorSourceSymbol, AuthorityAuthoritative, detectorSpecs)...)
	}
	return regs
}

func rejectionAndResponseRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, RejectionSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "is_directory", kind: SourceTypedEvent},
		{name: "not_found", kind: SourceTypedEvent},
		{name: "paintedwolf.path_denied", kind: SourceTypedEvent},
		{name: "paintedwolf.bulk_denied", kind: SourceTypedEvent},
		{name: "paintedwolf.binary_denied", kind: SourceTypedEvent},
		{name: "paintedwolf.mode_denied", kind: SourceTypedEvent},
		{name: "paintedwolf.path_escape", kind: SourceTypedEvent},
		{name: "paintedwolf.beyond_eof", kind: SourceTypedEvent},
		{name: "paintedwolf.not_running", kind: SourceTypedEvent},
		{name: "paintedwolf.unsupported", kind: SourceTypedEvent},
		{name: "paintedwolf.resource_limit", kind: SourceTypedEvent},
		{name: "paintedwolf.conflict", kind: SourceTypedEvent},
		{name: "paintedwolf.path_required", kind: SourceTypedEvent},
		{name: "paintedwolf.id_required", kind: SourceTypedEvent},
		{name: "paintedwolf.policy_denied", kind: SourceTypedEvent},
		{name: "paintedwolf.unknown_target", kind: SourceTypedEvent},
		{name: "paintedwolf.missing", kind: SourceTypedEvent},
		{name: "paintedwolf.forbidden", kind: SourceTypedEvent},
		{name: "paintedwolf.selector_empty", kind: SourceTypedEvent},
		{name: "paintedwolf.selector_ambiguous", kind: SourceTypedEvent},
		{name: "paintedwolf.reject_observation", kind: SourceTypedEvent},
		{name: "paintedwolf.response_tools_callable", kind: SourceTypedEvent},
		{name: "paintedwolf.response_structured_output", kind: SourceTypedEvent},
	})
}

func mcpDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	if !env.Profiles[oarcopy.ProfileMCP] {
		return nil
	}
	return buildDomainRegistrations(env, MCPSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "mcp_server_id", kind: SourceTypedEvent},
		{name: "mcp_tool_name", kind: SourceTypedEvent},
		{name: "mcp_qualified_tool", kind: SourceTypedEvent},
		{name: "mcp_server_configured", kind: SourceCatalogProperty},
		{name: "mcp_server_enabled", kind: SourceCatalogProperty},
		{name: "mcp_configured_servers", kind: SourceCatalogProperty},
		{name: "mcp_enabled_servers", kind: SourceCatalogProperty},
		{name: "mcp_call_ok", kind: SourceTypedEvent},
		{name: "mcp_error_code", kind: SourceTypedEvent},
		{name: "mcp_schema_matched", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "mcp_result", kind: SourceTypedEvent},
	})
}

func hostCounterDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, CountersSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.repeated_rejection_code", kind: SourceLedgerRecord},
		{name: "paintedwolf.repeat_count", kind: SourceLedgerRecord},
		{name: "paintedwolf.fruitless_search_run", kind: SourceLedgerRecord},
		{name: "paintedwolf.code_reject_responses", kind: SourceLedgerRecord},
		{name: "paintedwolf.deferred_unactivated", kind: SourceLedgerRecord},
	})
}

func credentialDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, CredentialSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.assignment", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "paintedwolf.listed", kind: SourceTypedEvent, capture: CaptureLazy},
		{name: "paintedwolf.credential_length", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.credential_distinct_words", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.credential_longest_run", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.credential_run_classes", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.credential_fingerprint", kind: SourcePureDerivation, capture: CaptureLazy},
		{name: "paintedwolf.credential_harvested", kind: SourceLedgerRecord, capture: CaptureLazy},
		{name: "paintedwolf.credential_ignored", kind: SourceLedgerRecord, capture: CaptureLazy},
	})
}

func recoveryToolsDomainRegistrations(env *oarcore.Environment) []BindingRegistration {
	specs := []domainFactSpec{
		{name: "paintedwolf.offered_tools", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_operation_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_external_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_process_capability_fields", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_command_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.ask_user_secret_allowed", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.ask_user_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.task_callable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.surface_snapshot_handles", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_loader_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.uncompressed_reader_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_stream_edit_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.stream_edit_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_archive_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.archive_unzip_stream_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.archive_tar_list_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.archive_tar_extract_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.archive_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_mutation_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.mutation_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_secret_config_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.secret_jq_edit_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.secret_external_command_admitted", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.secret_variable_admitted", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.secret_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_source_read_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.source_read_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_range_read_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.range_read_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_text_search_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.text_search_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_file_read_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.file_read_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_raw_read_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.raw_read_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_large_read_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.large_read_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.admitted_read_addressing_forms", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.read_symbol_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.read_range_call", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.read_window_calls", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.read_addressing_forms_loadable_without_schema", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_jq_edit_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_git_config_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_wc_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_tee_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_sed_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_find_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_grep_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
		{name: "paintedwolf.command_repo_map_reachable", kind: SourceCatalogProperty, capture: CaptureLazy},
	}
	for _, fact := range CanCallFacts() {
		specs = append(specs, domainFactSpec{
			name:    oarcopy.HostFactNamespace + "." + fact,
			kind:    SourceCatalogProperty,
			capture: CaptureLazy,
		})
	}
	return buildDomainRegistrations(env, RecoveryToolsSourceSymbol, AuthorityAuthoritative, specs)
}

func diagnosticKnowledgeRegistrations(env *oarcore.Environment) []BindingRegistration {
	return buildDomainRegistrations(env, DiagnosticKnowledgeSourceSymbol, AuthorityAuthoritative, []domainFactSpec{
		{name: "paintedwolf.revision_change_observed", kind: SourcePureDerivation},
		{name: "paintedwolf.limit_observation_known", kind: SourcePureDerivation},
		{name: "paintedwolf.glob_limit_known", kind: SourcePureDerivation},
		{name: "paintedwolf.background_limit_known", kind: SourcePureDerivation},
		{name: "paintedwolf.awaited_capacity_known", kind: SourcePureDerivation},
		{name: "paintedwolf.failure_count_known", kind: SourcePureDerivation},
	})
}

// diagnosticProjectionRegistrations binds copy/occurrence diagnostic metadata facts from
// occurrenceFactDecls that are not owned by a stronger authoritative or engine domain.
// Because it only inspects occurrenceFactDecls, an unbound structural fact in factDecls
// still fails assembly completeness.
func diagnosticProjectionRegistrations(
	env *oarcore.Environment,
	alreadyBound map[string]bool,
) []BindingRegistration {
	var out []BindingRegistration
	for _, d := range occurrenceFactDecls {
		name := publishedName(d.name, d.tier)
		if alreadyBound[name] || toolPropertyFacts[name] {
			continue
		}
		decl, ok := env.Facts[name]
		if !ok {
			continue
		}
		out = append(out, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          name,
			FactType:      decl.Type,
			Source:        FactSource{Symbol: DiagnosticProjectionSourceSymbol, Kind: SourceDiagnostic},
			Applicability: FactApplicability{AllApplicableAnchors: true},
			Capture:       CaptureOccurrence,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityDiagnostic,
		})
	}
	return out
}

// isDiagnosticAuthoritativeFact reports whether name is registered under a specific
// authoritative source rather than generic diagnostic projection.
func validateNoDuplicateProviderName(regs []BindingRegistration) error {
	seen := make(map[string]string, len(regs))
	for _, reg := range regs {
		if reg.Kind != BindingKindFact {
			continue
		}
		key := fmt.Sprintf("%s|%v|%s|%s|%s",
			reg.Name,
			reg.Applicability.AllApplicableAnchors,
			strings.Join(reg.Applicability.Anchors, ","),
			strings.Join(reg.Applicability.EventKinds, ","),
			strings.Join(reg.Applicability.SessionRoles, ","),
		)
		if prev, dup := seen[key]; dup {
			return fmt.Errorf("oar host bindings: duplicate fact registration %s (%s and %s)", reg.Name, prev, reg.Source.Symbol)
		}
		seen[key] = reg.Source.Symbol
	}
	return nil
}
