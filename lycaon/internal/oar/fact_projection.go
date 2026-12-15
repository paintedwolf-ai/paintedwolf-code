package oar

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// activation publishes occurrence facts under their rule-visible names.
// occurrenceIdentityFacts are host facts the occurrence itself establishes —
// rejection identity, caller, role, profile, posture, anchor, and counters —
// which occurrence data never replaces.
var occurrenceIdentityFacts = map[string]bool{
	"paintedwolf.rejection_code": true, "paintedwolf.principal": true, "paintedwolf.principal_roles": true,
	"paintedwolf.session_role": true, "paintedwolf.tool_profile": true, "paintedwolf.session_posture": true,
	"paintedwolf.anchor": true, "paintedwolf.credential_decisions": true,
	"paintedwolf.active_worker_count": true, "paintedwolf.active_read_count": true, "paintedwolf.active_write_count": true,
	"paintedwolf.worker_spawn_blocked": true,
}

func activation(gc *GuardContext) map[string]any {
	bare := bareActivation(gc)
	tiers := bareFactTiers
	out := make(map[string]any, len(bare))
	for name, value := range bare {
		out[publishedName(name, tiers[name])] = value
	}
	if gc != nil {
		for name, value := range oarcopy.FactsFromData(gc.ObservationData) {
			// Rejection presentation metadata cannot replace canonical protocol observations.
			if !strings.HasPrefix(name, "paintedwolf.") || occurrenceIdentityFacts[name] {
				continue
			}
			// Host presentation fields are declared strings; serialize structured values at the boundary.
			if declaredFactTypes[name] == "string" && strings.HasPrefix(name, "paintedwolf.") {
				if value == nil {
					value = ""
				} else if _, ok := value.(string); !ok {
					if encoded, err := json.Marshal(value); err == nil {
						value = string(encoded)
					}
				}
			}
			out[name] = value
		}
		for name, value := range gc.Published {
			out[name] = value
		}
		// The operation is the reached native operation beneath command, otherwise
		// the actual tool. Selectors name it without impersonating a tool call.
		operation, _ := out["paintedwolf.native_operation"].(string)
		if operation == "" {
			operation = gc.Invocation.Tool
		}
		out["paintedwolf.operation"] = operation
		// The canonical command spelling follows the observed native operation,
		// never diagnostic data; tool legs have no single command form.
		nativeOperation, _ := out["paintedwolf.native_operation"].(string)
		if form := oarcopy.CommandFormOf(nativeOperation); form != "" {
			out["paintedwolf.command_form"] = form
		} else {
			delete(out, "paintedwolf.command_form")
		}
		// Authoritative invocation and diagnostic facts overwrite any untrusted keys in ObservationData or Published.
		oarcopy.PublishInvocationRecovery(out, gc.Invocation.Tool, gc.Invocation.ToolArgs, gc.Invocation.CapabilityContract)
		narrowCapabilityRecoveryByProjectedSchema(out, gc.Reach, gc.Invocation.Tool)
		oarcopy.PublishDiagnosticKnowledge(out, gc.ObservationData)
		// A sandbox refusal names its sockets outside the observation data.
		if len(gc.Refusals.RefusedSocketPaths) > 0 {
			oarcopy.PublishSocketReferences(out, gc.Refusals.RefusedSocketPaths)
		}
		if len(gc.Refusals.RefusedOwnSocketPaths) > 0 || len(gc.Refusals.OwnSocketReferences) > 0 {
			oarcopy.PublishOwnSocketReferences(out, gc.Refusals.RefusedOwnSocketPaths, gc.Refusals.OwnSocketReferences)
		}

		// Occurrence data never replaces the counts the engine maintains.
		out["fire_count"], out["breaker_count"], out["paintedwolf.anchor"] = gc.Counters.FireCount, gc.Counters.BreakerCount, gc.Anchor
		out["same_code_reject_run"], out["same_call_run"] = gc.Counters.SameCodeRejectRun, gc.Counters.SameCallRun
		out["paintedwolf.credential_decisions"] = gc.Counters.CredentialDecisions
	}
	return out
}

func narrowCapabilityRecoveryByProjectedSchema(out map[string]any, reach toolreach.Request, tool string) {
	if !reach.Known() || tool == "" || reach.Status(tool) != toolreach.Callable {
		return
	}
	if _, hasSchema := reach.ToolSchema(tool); !hasSchema {
		return
	}
	if cur, ok := out["paintedwolf.capability_request_fields"].([]string); ok {
		admitted := make([]string, 0, len(cur))
		for _, field := range cur {
			if reach.AcceptsField(tool, "capability_request."+field) {
				admitted = append(admitted, field)
			}
		}
		out["paintedwolf.capability_request_fields"] = admitted
	}
	for _, field := range toolcontract.CapabilityRequestFields() {
		if !reach.AcceptsField(tool, "capability_request."+field) {
			out["paintedwolf.supports_"+field] = false
			out["paintedwolf.missing_capability_"+field] = false
		}
	}
}

func bareActivation(gc *GuardContext) map[string]any {
	if gc == nil {
		gc = NewGuardContext()
	}
	out := map[string]any{
		"tool":                                gc.Invocation.Tool,
		"tool_args":                           mapOrEmpty(gc.Invocation.ToolArgs),
		"command_operation_reachable":         false,
		"command_external_reachable":          false,
		"admitted_process_capability_fields":  []string{},
		"command_loadable_without_schema":     false,
		"admitted_command_forms":              []string{},
		"unpublished_tool_text_pending":       gc.Session.UnpublishedToolTextPending,
		"mid_turn_citations_required":         gc.Session.MidTurnCitationsRequired,
		"mid_turn_citation_attempted":         gc.Session.MidTurnCitationAttempted,
		"mid_turn_evidence_unreadable":        gc.Session.MidTurnEvidenceUnreadable,
		"last_assistant":                      gc.Session.LastAssistant,
		"turn_tools":                          strList(gc.Session.TurnTools),
		"session_posture":                     gc.Session.SessionPosture,
		"session_mode":                        gc.Session.SessionMode,
		"ask_worker_writes":                   gc.Workers.AskWorkerWrites,
		"surface":                             gc.Session.Surface,
		"session_role":                        gc.Session.Role,
		"scratch_available":                   gc.Session.ScratchAvailable,
		"workers_idle":                        gc.Workers.WorkersIdle,
		"worker_spawn_blocked":                gc.Workers.WorkerSpawnBlocked,
		"active_worker_count":                 gc.Workers.ActiveWorkerCount,
		"pending_overlay_promote":             gc.Workers.PendingOverlayPromote,
		"surface_may_finish":                  gc.Session.SurfaceMayFinish,
		"is_host_cycle_turn":                  gc.Session.IsHostCycleTurn,
		"batch_phase":                         gc.Workflow.BatchPhase,
		"batch_closed":                        gc.Workflow.BatchClosed,
		"progress_open_items":                 gc.Progress.ProgressOpenItems,
		"progress_has_one_open_item":          gc.Progress.ProgressOpenItems == 1,
		"progress_has_open_steps":             gc.Progress.ProgressHasOpenSteps,
		"closeout_has_answer":                 gc.Progress.CloseoutHasAnswer,
		"closeout_only_repair_directives":     gc.Progress.CloseoutOnlyRepairDirectives,
		"task_envelope_echo":                  gc.Progress.TaskEnvelopeEcho,
		"closeout_surface":                    gc.Session.CloseoutSurface,
		"progress_reconcile_needed":           gc.Progress.ProgressReconcileNeeded,
		"verify_required":                     gc.Progress.VerifyRequired,
		"verifier_pass":                       gc.Progress.VerifierPass,
		"synthesis_wrapup_tool_forbidden":     gc.Workflow.SynthesisWrapupToolForbidden,
		"progress_closure_armed":              gc.Progress.ProgressClosureArmed,
		"progress_gated_tool":                 gc.Progress.ProgressGatedTool,
		"progress_missing":                    gc.Progress.ProgressMissing,
		"path_is_worker_branch":               gc.Workers.PathIsWorkerBranch,
		"verify_has_command":                  gc.Progress.VerifyHasCommand,
		"verify_declared":                     gc.Progress.VerifyDeclared,
		"pending_user_input":                  gc.Session.PendingUserInput,
		"stub_valid":                          gc.Session.StubValid,
		"pattern_parse_ok":                    gc.Invocation.PatternParseOK,
		"arg_validation_errors":               strList(gc.Invocation.ArgValidationErrors),
		"worker_leg":                          gc.Session.WorkerLeg,
		"action_host_resource_denials":        strList(gc.Access.ActionHostResourceDenials),
		"response_tools_callable":             gc.Response.ToolsCallable,
		"response_structured_output":          gc.Response.StructuredOutput,
		"ordinary_write_paths":                strList(gc.Refusals.OrdinaryWritePaths),
		"ordinary_write_grants":               strList(gc.Refusals.OrdinaryWriteGrants),
		"refused_write_paths":                 strList(gc.Refusals.RefusedWritePaths),
		"refused_write_grants":                strList(gc.Refusals.RefusedWriteGrants),
		"optional_read_paths":                 strList(gc.Refusals.OptionalReadPaths),
		"refused_read_paths":                  strList(gc.Refusals.RefusedReadPaths),
		"refused_read_grants":                 strList(gc.Refusals.RefusedReadGrants),
		"refused_multiple_read_grants":        len(gc.Refusals.RefusedReadGrants) > 1,
		"refused_credential_store_paths":      strList(gc.Refusals.RefusedCredentialStorePaths),
		"receiving_tool_summarize":            gc.Invocation.Tool == "summarize",
		"refused_terminal_read_paths":         strList(gc.Refusals.RefusedTerminalReadPaths),
		"refused_terminal_write_paths":        strList(gc.Refusals.RefusedTerminalWritePaths),
		"refused_socket_paths":                strList(gc.Refusals.RefusedSocketPaths),
		"own_socket_reference_available":      gc.Refusals.OwnSocketReferenceAvailable,
		"refused_own_socket_paths":            strList(gc.Refusals.RefusedOwnSocketPaths),
		"refused_socket_host_resources":       strList(gc.Refusals.RefusedSocketHostResources),
		"refused_connect_ports":               strList(gc.Refusals.RefusedConnectPorts),
		"refused_listen_ports":                strList(gc.Refusals.RefusedListenPorts),
		"refused_signals":                     strList(gc.Refusals.RefusedSignals),
		"unsandboxed_refusals":                strList(gc.Refusals.UnsandboxedRefusals),
		"worktree_stale_paths":                strList(gc.Source.WorktreeStalePaths),
		"worktree_leftover_paths":             strList(gc.Source.WorktreeLeftoverPaths),
		"worktree_conflict_paths":             strList(gc.Source.WorktreeConflictPaths),
		"tool_is_state":                       gc.Invocation.ToolIsState,
		"tool_is_delegation":                  gc.Invocation.ToolIsDelegation,
		"tool_is_python":                      gc.Invocation.ToolIsPython,
		"tool_is_program":                     gc.Invocation.ToolIsProgram,
		"tool_is_task":                        gc.Invocation.ToolIsTask,
		"tool_payload_chunkable":              gc.Invocation.ToolPayloadChunkable,
		"tool_is_handoff":                     gc.Invocation.ToolIsHandoff,
		"unobserved_cited_paths":              strList(gc.Grounding.UnobservedCitedPaths),
		"unobserved_cited_urls":               strList(gc.Grounding.UnobservedCitedURLs),
		"unobserved_cited_handles":            strList(gc.Grounding.UnobservedCitedHandles),
		"claims_completion":                   gc.Grounding.ClaimsCompletion,
		"has_matching_ledger_job":             gc.Grounding.HasMatchingLedgerJob,
		"worker_summary_present":              gc.Grounding.WorkerSummaryPresent,
		"worker_artifact_present":             gc.Grounding.WorkerArtifactPresent,
		"worker_artifact_measured":            gc.Grounding.WorkerArtifactMeasured,
		"repeated_rejection_code":             gc.Counters.RepeatedRejectCode,
		"worker_attempted_mutation":           gc.Workers.WorkerAttemptedMutation,
		"batch_ready_ignoring_progress":       gc.Workflow.BatchReadyIgnoringProgress,
		"synthesis_delay_count":               gc.Workflow.SynthesisDelayCount,
		"scope_mode":                          gc.Workers.ScopeMode,
		"profile_mutation_capable":            gc.Workers.ProfileMutationCapable,
		"base_overlay_id":                     gc.Workers.BaseOverlayID,
		"base_overlay_resolves":               gc.Workers.BaseOverlayResolves,
		"base_overlay_checked":                gc.Workers.BaseOverlayChecked,
		"base_overlay_pending":                gc.Workers.BaseOverlayPending,
		"active_read_count":                   gc.Workers.ActiveReadCount,
		"active_write_count":                  gc.Workers.ActiveWriteCount,
		"max_workers":                         gc.Workers.MaxWorkers,
		"max_read_workers":                    gc.Workers.MaxReadWorkers,
		"max_write_workers":                   gc.Workers.MaxWriteWorkers,
		"citation_unverifiable":               gc.Grounding.CitationUnverifiable,
		"scout_survey_evidence_present":       gc.Grounding.ScoutSurveyEvidencePresent,
		"surface_claim_ungrounded":            gc.Grounding.SurfaceClaimUngrounded,
		"page_measure_ungrounded":             gc.Grounding.PageMeasureUngrounded,
		"agent_is_scout":                      gc.Workers.AgentIsScout,
		"agent_is_implementer":                gc.Workers.AgentIsImplementer,
		"profile_surveys_project_tree":        gc.Grounding.ProfileSurveysProjectTree,
		"ask_user_secret_allowed":             false,
		"ask_user_loadable_without_schema":    false,
		"task_callable":                       false,
		"surface_snapshot_handles":            []string{},
		"repo_known_empty":                    gc.Grounding.RepoKnownEmpty,
		"last_audit_ungrounded":               gc.Grounding.LastAuditUngrounded,
		"grounding_escalated":                 gc.Grounding.GroundingEscalated,
		"prompt_injection_score":              gc.Content.PromptInjectionScore,
		"jailbreak_score":                     gc.Content.JailbreakScore,
		"pii_entities":                        mapList(gc.Content.PIIEntities),
		"secret_matches":                      mapList(gc.Content.SecretMatches),
		"editorconfig_mismatch":               gc.Source.EditorConfigMismatch,
		"syntax_check_overridden":             gc.Source.SyntaxCheckOverridden,
		"source_analysis_unavailable":         gc.Source.SourceAnalysisUnavailable,
		"http_request_web_page":               gc.Invocation.HTTPRequestWebPage,
		"http_request_loopback_other_session": gc.Invocation.HTTPRequestLoopbackOtherSession,
		"git_no_repository_on_write_leg":      gc.Source.GitNoRepositoryOnWriteLeg,
		"reproduced_source_lines":             gc.Source.ReproducedSourceLines,
		"reproduced_source_file_lines":        gc.Source.ReproducedSourceFileLines,
		"reproduced_source_path":              gc.Source.ReproducedSourcePath,
		"reproduced_source_start_line":        gc.Source.ReproducedSourceStartLine,
		"reproduced_source_end_line":          gc.Source.ReproducedSourceEndLine,
	}
	maps.Copy(out, counterActivation(gc))
	maps.Copy(out, mcpActivation(gc))
	maps.Copy(out, executionActivation(gc))
	maps.Copy(out, rejectObservationActivation(gc))
	maps.Copy(out, sessionActivation(gc))
	maps.Copy(out, workflowActivation(gc))
	return out
}

// counterActivation projects the per-session counts the engine maintains.
func counterActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"fire_count":            gc.Counters.FireCount,
		"breaker_count":         gc.Counters.BreakerCount,
		"same_code_reject_run":  gc.Counters.SameCodeRejectRun,
		"same_call_run":         gc.Counters.SameCallRun,
		"credential_decisions":  gc.Counters.CredentialDecisions,
		"repeat_count":          gc.Counters.RepeatCount,
		"fruitless_search_run":  gc.Counters.FruitlessSearchRun,
		"code_reject_responses": gc.Counters.CodeRejectResponses,
		"deferred_unactivated":  gc.Counters.DeferredUnactivated,
	}
}

type mcpFactBinding struct {
	name string
	typ  oarcore.FactType
	eval func(*GuardContext) any
}

func bindMCPString(name string, eval func(*GuardContext) string) mcpFactBinding {
	return mcpFactBinding{name: name, typ: oarcore.TypeString, eval: func(gc *GuardContext) any { return eval(gc) }}
}

func bindMCPBool(name string, eval func(*GuardContext) bool) mcpFactBinding {
	return mcpFactBinding{name: name, typ: oarcore.TypeBool, eval: func(gc *GuardContext) any { return eval(gc) }}
}

func bindMCPStringList(name string, eval func(*GuardContext) []string) mcpFactBinding {
	return mcpFactBinding{name: name, typ: oarcore.TypeListString, eval: func(gc *GuardContext) any { return eval(gc) }}
}

func bindMCPMap(name string, eval func(*GuardContext) map[string]any) mcpFactBinding {
	return mcpFactBinding{name: name, typ: oarcore.TypeMap, eval: func(gc *GuardContext) any { return eval(gc) }}
}

func registeredMCPBindings() []mcpFactBinding {
	return []mcpFactBinding{
		bindMCPString("mcp_server_id", func(gc *GuardContext) string { return gc.MCP.MCPServerID }),
		bindMCPString("mcp_tool_name", func(gc *GuardContext) string { return gc.MCP.MCPToolName }),
		bindMCPString("mcp_qualified_tool", func(gc *GuardContext) string { return gc.MCP.MCPQualifiedTool }),
		bindMCPBool("mcp_server_configured", func(gc *GuardContext) bool { return gc.MCP.MCPServerConfigured }),
		bindMCPBool("mcp_server_enabled", func(gc *GuardContext) bool { return gc.MCP.MCPServerEnabled }),
		bindMCPStringList("mcp_configured_servers", func(gc *GuardContext) []string { return gc.MCP.configuredServers() }),
		bindMCPStringList("mcp_enabled_servers", func(gc *GuardContext) []string { return gc.MCP.enabledServers() }),
		bindMCPMap("mcp_result", func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.MCP.MCPFields) }),
		bindMCPBool("mcp_call_ok", func(gc *GuardContext) bool { return gc.MCP.MCPCallOK }),
		bindMCPString("mcp_error_code", func(gc *GuardContext) string { return gc.MCP.MCPErrorCode }),
		bindMCPBool("mcp_schema_matched", func(gc *GuardContext) bool { return gc.MCP.MCPSchemaMatched }),
	}
}

func resolveMCPBindings(profile oarcore.ProfileDef, bindings []mcpFactBinding) ([]mcpFactBinding, error) {
	byName := make(map[string]mcpFactBinding, len(bindings))
	for _, b := range bindings {
		if _, dup := byName[b.name]; dup {
			return nil, fmt.Errorf("oar: duplicate MCP fact binding %q", b.name)
		}
		declaredType, declared := profile.Facts[b.name]
		if !declared {
			return nil, fmt.Errorf("oar: undeclared MCP fact binding %q", b.name)
		}
		if b.typ != declaredType {
			return nil, fmt.Errorf("oar: MCP fact binding %q has type %q, want %q", b.name, b.typ, declaredType)
		}
		byName[b.name] = b
	}
	names := make([]string, 0, len(profile.Facts))
	for name := range profile.Facts {
		names = append(names, name)
	}
	sort.Strings(names)
	resolved := make([]mcpFactBinding, 0, len(names))
	for _, name := range names {
		b, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("oar: missing MCP fact binding for standard profile fact %q", name)
		}
		resolved = append(resolved, b)
	}
	return resolved, nil
}

var mcpBindings, mcpBindingsErr = resolveMCPBindings(
	oarcore.StandardProfiles()[oarcopy.ProfileMCP],
	registeredMCPBindings(),
)

func mcpActivation(gc *GuardContext) map[string]any {
	out := make(map[string]any, len(mcpBindings))
	for _, b := range mcpBindings {
		out[b.name] = b.eval(gc)
	}
	return out
}

func executionActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"confine_applied":                  gc.Execution.ConfineApplied,
		"network_mode":                     gc.Execution.NetworkMode,
		"denial_subject":                   gc.Execution.DenialSubject,
		"confine_signals":                  strList(gc.Execution.ConfineSignals),
		"failed_stages":                    strList(gc.Execution.FailedStages),
		"process_running":                  gc.Execution.ProcessRunning,
		"settled_processes":                gc.Execution.SettledProcesses,
		"git_transport_cause":              gc.Execution.GitTransportCause,
		"git_transport_stage":              gc.Execution.GitTransportStage,
		"git_transport_destination":        gc.Execution.GitTransportDestination,
		"git_transport_port":               gc.Execution.GitTransportPort,
		"git_transport_loopback_retryable": gc.Execution.GitTransportLoopbackRetryable,
		"git_transport_policy_reason":      gc.Execution.GitTransportPolicyReason,
		"git_transport_error_class":        gc.Execution.GitTransportErrorClass,
		"git_transport_command":            gc.Execution.GitTransportCommand,
		"git_transport_exit_code":          gc.Execution.GitTransportExitCode,
		"completed_stages":                 strList(gc.Execution.CompletedStages),
		"gh_credential_store_refused":      gc.Execution.GHCredentialStoreRefused,
		"ssh_failure_cause":                gc.Execution.SSHFailureCause,
		"ssh_stage":                        gc.Execution.SSHStage,
		"ssh_destination":                  gc.Execution.SSHDestination,
		"ssh_trust_path":                   gc.Execution.SSHTrustPath,
		"ssh_agent_socket":                 gc.Execution.SSHAgentSocket,
		"ssh_probed_paths":                 strList(gc.Execution.SSHProbedPaths),
		"ssh_client_is_native_git":         gc.Execution.SSHClientIsNativeGit,
	}
}

// rejectObservationActivation defines the structured tool-rejection vocabulary:
// what the host observed about a call it refused, one fact per cause.
func rejectObservationActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"command_not_argv":   gc.Invocation.CommandNotArgv,
		"is_directory":       gc.Rejection.IsDirectory,
		"not_found":          gc.Rejection.NotFound,
		"path_outside_scope": EvalPathOutsideScope(gc, gc.Invocation.Tool),
		"path_denied":        gc.Rejection.PathDenied,
		"bulk_denied":        gc.Rejection.BulkDenied,
		"binary_denied":      gc.Rejection.BinaryDenied,
		"mode_denied":        gc.Rejection.ModeDenied,
		"path_escape":        gc.Rejection.PathEscape,
		"beyond_eof":         gc.Rejection.BeyondEOF,
		"not_running":        gc.Rejection.NotRunning,
		"unsupported":        gc.Rejection.Unsupported,
		"resource_limit":     gc.Rejection.ResourceLimit,
		"conflict":           gc.Rejection.Conflict,
		"path_required":      gc.Rejection.PathRequired,
		"id_required":        gc.Rejection.IDRequired,
		"policy_denied":      gc.Rejection.PolicyDenied,
		"unknown_target":     gc.Rejection.UnknownTarget,
		"missing":            gc.Rejection.Missing,
		"forbidden":          gc.Rejection.Forbidden,
		"selector_empty":     gc.Rejection.SelectorEmpty,
		"selector_ambiguous": gc.Rejection.SelectorAmbiguous,
		"reject_observation": gc.Rejection.RejectObservation,
		"rejection_code":     gc.ObservedRejectCode,
	}
}

// workflowActivation defines manifest-phase and durable workflow gate observations.
func workflowActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"phase":                         gc.Session.Phase,
		"review_loop_active":            gc.Workflow.ReviewLoopActive,
		"review_verdict_gate_open":      gc.Workflow.ReviewVerdictGateOpen,
		"verdict_delay_count":           gc.Workflow.VerdictDelayCount,
		"closeout_gates_open":           gc.Workflow.CloseoutGatesOpen,
		"closeout_gate_open_leaves":     gc.Workflow.CloseoutGateOpenLeaves,
		"workflow_report_phase_pending": gc.Workflow.WorkflowReportPhasePending,
		"phase_obligation_pending":      gc.Workflow.PhaseObligationPending,
		"phase_obligation_kinds":        gc.Workflow.PhaseObligationKinds,
	}
}

// sessionActivation projects the core profile, caller identity,
// content provenance, and argument diagnostics.
func sessionActivation(gc *GuardContext) map[string]any {
	return map[string]any{
		"anchor":                     gc.Anchor,
		"tool_profile":               gc.Session.PermissionProfile,
		"principal":                  gc.Session.Principal,
		"principal_roles":            strList(gc.Session.PrincipalRoles),
		"content_length":             gc.Content.ContentLength,
		"content_roles":              strList(gc.Content.ContentRoles),
		"content_origins":            strList(gc.Content.ContentOrigins),
		"content_authorities":        strList(gc.Content.ContentAuthorities),
		"content_trust_tiers":        strList(gc.Content.ContentTrustTiers),
		"content_sources":            strList(gc.Content.ContentSources),
		"content_segment_count":      gc.Content.ContentSegmentCount,
		"content_contains_untrusted": gc.Content.ContentContainsUntrusted,
		"arg_validation_reason":      gc.Invocation.ArgValidationReason,
		"arg_validation_field":       gc.Invocation.ArgValidationField,
	}
}

func mapOrEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func strList(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func mapList(v []any) []map[string]any {
	if len(v) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(v))
	for _, item := range v {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
