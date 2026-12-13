package oar

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type factEntry struct {
	name  string
	value any
}

func publishDomainEntries(pub *FactPublisher, sourceSymbol string, entries []factEntry) error {
	if !pub.set.hasSourceSymbol(sourceSymbol) {
		return nil
	}
	sp, err := pub.ForSource(sourceSymbol)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if len(pub.set.FactBindings(entry.name)) == 0 {
			continue
		}
		if err := pub.publishBoundValue(entry.name, entry.value, sp.sourceSymbol); err != nil {
			return err
		}
	}
	return nil
}

func publishTypedDomains(pub *FactPublisher, gc *GuardContext) error {
	if err := publishInvocationDomain(pub, gc); err != nil {
		return err
	}
	if err := publishSessionDomain(pub, gc); err != nil {
		return err
	}
	if err := publishProgressDomain(pub, gc); err != nil {
		return err
	}
	if err := publishWorkflowDomain(pub, gc); err != nil {
		return err
	}
	if err := publishWorkersDomain(pub, gc); err != nil {
		return err
	}
	if err := publishGroundingDomain(pub, gc); err != nil {
		return err
	}
	if err := publishExecutionDomain(pub, gc); err != nil {
		return err
	}
	if err := publishRefusalsDomain(pub, gc); err != nil {
		return err
	}
	if err := publishSourceDomain(pub, gc); err != nil {
		return err
	}
	if err := publishAccessDomain(pub, gc); err != nil {
		return err
	}
	if err := publishContentAndDetectorDomain(pub, gc); err != nil {
		return err
	}
	if err := publishRejectionAndResponseDomain(pub, gc); err != nil {
		return err
	}
	if err := publishMCPDomain(pub, gc); err != nil {
		return err
	}
	if err := publishHostCountersDomain(pub, gc); err != nil {
		return err
	}
	return publishCredentialDomain(pub, gc)
}

func publishInvocationDomain(pub *FactPublisher, gc *GuardContext) error {
	nativeOp := gc.Invocation.NativeOperation
	operation := nativeOp
	if operation == "" {
		operation = gc.Invocation.Tool
	}
	entries := []factEntry{
		{"tool", gc.Invocation.Tool},
		{"tool_args", mapOrEmpty(gc.Invocation.ToolArgs)},
		{"paintedwolf.pattern_parse_ok", gc.Invocation.PatternParseOK},
		{"paintedwolf.arg_validation_errors", strList(gc.Invocation.ArgValidationErrors)},
		{"paintedwolf.arg_validation_reason", gc.Invocation.ArgValidationReason},
		{"paintedwolf.arg_validation_field", gc.Invocation.ArgValidationField},
		{"paintedwolf.command_not_argv", gc.Invocation.CommandNotArgv},
		{"paintedwolf.http_request_web_page", gc.Invocation.HTTPRequestWebPage},
		{"paintedwolf.http_request_loopback_other_session", gc.Invocation.HTTPRequestLoopbackOtherSession},
		{"paintedwolf.receiving_tool_summarize", gc.Invocation.Tool == "summarize"},
		{"paintedwolf.native_operation", nativeOp},
		{"paintedwolf.operation", operation},
	}
	if form := oarcopy.CommandFormOf(nativeOp); form != "" {
		entries = append(entries, factEntry{"paintedwolf.command_form", form})
	}
	return publishDomainEntries(pub, InvocationSourceSymbol, entries)
}

func publishSessionDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, SessionSourceSymbol, []factEntry{
		{"paintedwolf.unpublished_tool_text_pending", gc.Session.UnpublishedToolTextPending},
		{"paintedwolf.mid_turn_citations_required", gc.Session.MidTurnCitationsRequired},
		{"paintedwolf.mid_turn_citation_attempted", gc.Session.MidTurnCitationAttempted},
		{"paintedwolf.mid_turn_evidence_unreadable", gc.Session.MidTurnEvidenceUnreadable},
		{"paintedwolf.last_assistant", gc.Session.LastAssistant},
		{"paintedwolf.turn_tools", strList(gc.Session.TurnTools)},
		{"paintedwolf.session_mode", gc.Session.SessionMode},
		{"paintedwolf.surface", gc.Session.Surface},
		{"paintedwolf.scratch_available", gc.Session.ScratchAvailable},
		{"paintedwolf.surface_may_finish", gc.Session.SurfaceMayFinish},
		{"paintedwolf.is_host_cycle_turn", gc.Session.IsHostCycleTurn},
		{"paintedwolf.closeout_surface", gc.Session.CloseoutSurface},
		{"paintedwolf.pending_user_input", gc.Session.PendingUserInput},
		{"paintedwolf.stub_valid", gc.Session.StubValid},
		{"paintedwolf.worker_leg", gc.Session.WorkerLeg},
		{"paintedwolf.phase", gc.Session.Phase},
	})
}

func publishProgressDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, ProgressSourceSymbol, []factEntry{
		{"paintedwolf.progress_open_items", gc.Progress.ProgressOpenItems},
		{"paintedwolf.progress_has_one_open_item", gc.Progress.ProgressOpenItems == 1},
		{"paintedwolf.progress_has_open_steps", gc.Progress.ProgressHasOpenSteps},
		{"paintedwolf.progress_reconcile_needed", gc.Progress.ProgressReconcileNeeded},
		{"paintedwolf.progress_closure_armed", gc.Progress.ProgressClosureArmed},
		{"paintedwolf.progress_gated_tool", gc.Progress.ProgressGatedTool},
		{"paintedwolf.progress_missing", gc.Progress.ProgressMissing},
		{"paintedwolf.closeout_has_answer", gc.Progress.CloseoutHasAnswer},
		{"paintedwolf.closeout_only_repair_directives", gc.Progress.CloseoutOnlyRepairDirectives},
		{"paintedwolf.task_envelope_echo", gc.Progress.TaskEnvelopeEcho},
		{"paintedwolf.verify_required", gc.Progress.VerifyRequired},
		{"paintedwolf.verifier_pass", gc.Progress.VerifierPass},
		{"paintedwolf.verify_has_command", gc.Progress.VerifyHasCommand},
		{"paintedwolf.verify_declared", gc.Progress.VerifyDeclared},
	})
}

func publishWorkflowDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, WorkflowSourceSymbol, []factEntry{
		{"paintedwolf.batch_phase", gc.Workflow.BatchPhase},
		{"paintedwolf.batch_closed", gc.Workflow.BatchClosed},
		{"paintedwolf.synthesis_wrapup_tool_forbidden", gc.Workflow.SynthesisWrapupToolForbidden},
		{"paintedwolf.review_loop_active", gc.Workflow.ReviewLoopActive},
		{"paintedwolf.batch_ready_ignoring_progress", gc.Workflow.BatchReadyIgnoringProgress},
		{"paintedwolf.synthesis_delay_count", gc.Workflow.SynthesisDelayCount},
		{"paintedwolf.review_verdict_gate_open", gc.Workflow.ReviewVerdictGateOpen},
		{"paintedwolf.verdict_delay_count", gc.Workflow.VerdictDelayCount},
		{"paintedwolf.closeout_gates_open", gc.Workflow.CloseoutGatesOpen},
		{"paintedwolf.closeout_gate_open_leaves", gc.Workflow.CloseoutGateOpenLeaves},
		{"paintedwolf.workflow_report_phase_pending", gc.Workflow.WorkflowReportPhasePending},
		{"paintedwolf.phase_obligation_pending", gc.Workflow.PhaseObligationPending},
		{"paintedwolf.phase_obligation_kinds", gc.Workflow.PhaseObligationKinds},
	})
}

func publishWorkersDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, WorkersSourceSymbol, []factEntry{
		{"paintedwolf.ask_worker_writes", gc.Workers.AskWorkerWrites},
		{"paintedwolf.workers_idle", gc.Workers.WorkersIdle},
		{"paintedwolf.worker_spawn_blocked", gc.Workers.WorkerSpawnBlocked},
		{"paintedwolf.active_worker_count", gc.Workers.ActiveWorkerCount},
		{"paintedwolf.pending_overlay_promote", gc.Workers.PendingOverlayPromote},
		{"paintedwolf.path_is_worker_branch", gc.Workers.PathIsWorkerBranch},
		{"paintedwolf.worker_attempted_mutation", gc.Workers.WorkerAttemptedMutation},
		{"paintedwolf.scope_mode", gc.Workers.ScopeMode},
		{"paintedwolf.profile_mutation_capable", gc.Workers.ProfileMutationCapable},
		{"paintedwolf.base_overlay_id", gc.Workers.BaseOverlayID},
		{"paintedwolf.base_overlay_resolves", gc.Workers.BaseOverlayResolves},
		{"paintedwolf.base_overlay_checked", gc.Workers.BaseOverlayChecked},
		{"paintedwolf.base_overlay_pending", gc.Workers.BaseOverlayPending},
		{"paintedwolf.active_read_count", gc.Workers.ActiveReadCount},
		{"paintedwolf.active_write_count", gc.Workers.ActiveWriteCount},
		{"paintedwolf.max_workers", gc.Workers.MaxWorkers},
		{"paintedwolf.max_read_workers", gc.Workers.MaxReadWorkers},
		{"paintedwolf.max_write_workers", gc.Workers.MaxWriteWorkers},
		{"paintedwolf.agent_is_scout", gc.Workers.AgentIsScout},
		{"paintedwolf.agent_is_implementer", gc.Workers.AgentIsImplementer},
	})
}

func publishGroundingDomain(pub *FactPublisher, gc *GuardContext) error {
	entries := []factEntry{
		{"paintedwolf.unobserved_cited_paths", strList(gc.Grounding.UnobservedCitedPaths)},
		{"paintedwolf.unobserved_cited_urls", strList(gc.Grounding.UnobservedCitedURLs)},
		{"paintedwolf.unobserved_cited_handles", strList(gc.Grounding.UnobservedCitedHandles)},
		{"paintedwolf.claims_completion", gc.Grounding.ClaimsCompletion},
		{"paintedwolf.has_matching_ledger_job", gc.Grounding.HasMatchingLedgerJob},
		{"paintedwolf.worker_summary_present", gc.Grounding.WorkerSummaryPresent},
		{"paintedwolf.worker_artifact_present", gc.Grounding.WorkerArtifactPresent},
		{"paintedwolf.worker_artifact_measured", gc.Grounding.WorkerArtifactMeasured},
		{"paintedwolf.citation_unverifiable", gc.Grounding.CitationUnverifiable},
		{"paintedwolf.scout_survey_evidence_present", gc.Grounding.ScoutSurveyEvidencePresent},
		{"paintedwolf.surface_claim_ungrounded", gc.Grounding.SurfaceClaimUngrounded},
		{"paintedwolf.page_measure_ungrounded", gc.Grounding.PageMeasureUngrounded},
		{"paintedwolf.profile_surveys_project_tree", gc.Grounding.ProfileSurveysProjectTree},
		{"paintedwolf.repo_known_empty", gc.Grounding.RepoKnownEmpty},
		{"paintedwolf.last_audit_ungrounded", gc.Grounding.LastAuditUngrounded},
	}
	if gc.Grounding.GroundingEscalated || !pub.Present("paintedwolf.grounding_escalated") {
		entries = append(entries, factEntry{"paintedwolf.grounding_escalated", gc.Grounding.GroundingEscalated})
	}
	return publishDomainEntries(pub, GroundingSourceSymbol, entries)
}

func publishExecutionDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, ExecutionSourceSymbol, []factEntry{
		{"paintedwolf.confine_applied", gc.Execution.ConfineApplied},
		{"paintedwolf.network_mode", gc.Execution.NetworkMode},
		{"paintedwolf.denial_subject", gc.Execution.DenialSubject},
		{"paintedwolf.confine_signals", strList(gc.Execution.ConfineSignals)},
		{"paintedwolf.failed_stages", strList(gc.Execution.FailedStages)},
		{"paintedwolf.process_running", gc.Execution.ProcessRunning},
		{"paintedwolf.settled_processes", gc.Execution.SettledProcesses},
		{"paintedwolf.git_transport_cause", gc.Execution.GitTransportCause},
		{"paintedwolf.git_transport_stage", gc.Execution.GitTransportStage},
		{"paintedwolf.git_transport_destination", gc.Execution.GitTransportDestination},
		{"paintedwolf.git_transport_port", gc.Execution.GitTransportPort},
		{"paintedwolf.git_transport_loopback_retryable", gc.Execution.GitTransportLoopbackRetryable},
		{"paintedwolf.git_transport_policy_reason", gc.Execution.GitTransportPolicyReason},
		{"paintedwolf.git_transport_error_class", gc.Execution.GitTransportErrorClass},
		{"paintedwolf.git_transport_command", gc.Execution.GitTransportCommand},
		{"paintedwolf.git_transport_exit_code", gc.Execution.GitTransportExitCode},
		{"paintedwolf.completed_stages", strList(gc.Execution.CompletedStages)},
		{"paintedwolf.gh_credential_store_refused", gc.Execution.GHCredentialStoreRefused},
		{"paintedwolf.ssh_failure_cause", gc.Execution.SSHFailureCause},
		{"paintedwolf.ssh_stage", gc.Execution.SSHStage},
		{"paintedwolf.ssh_destination", gc.Execution.SSHDestination},
		{"paintedwolf.ssh_trust_path", gc.Execution.SSHTrustPath},
		{"paintedwolf.ssh_agent_socket", gc.Execution.SSHAgentSocket},
		{"paintedwolf.ssh_probed_paths", strList(gc.Execution.SSHProbedPaths)},
		{"paintedwolf.ssh_client_is_native_git", gc.Execution.SSHClientIsNativeGit},
	})
}

func publishRefusalsDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, RefusalsSourceSymbol, []factEntry{
		{"paintedwolf.ordinary_write_paths", strList(gc.Refusals.OrdinaryWritePaths)},
		{"paintedwolf.ordinary_write_grants", strList(gc.Refusals.OrdinaryWriteGrants)},
		{"paintedwolf.refused_write_paths", strList(gc.Refusals.RefusedWritePaths)},
		{"paintedwolf.refused_write_grants", strList(gc.Refusals.RefusedWriteGrants)},
		{"paintedwolf.refused_read_paths", strList(gc.Refusals.RefusedReadPaths)},
		{"paintedwolf.optional_read_paths", strList(gc.Refusals.OptionalReadPaths)},
		{"paintedwolf.refused_read_grants", strList(gc.Refusals.RefusedReadGrants)},
		{"paintedwolf.refused_multiple_read_grants", len(gc.Refusals.RefusedReadGrants) > 1},
		{"paintedwolf.refused_credential_store_paths", strList(gc.Refusals.RefusedCredentialStorePaths)},
		{"paintedwolf.refused_terminal_read_paths", strList(gc.Refusals.RefusedTerminalReadPaths)},
		{"paintedwolf.refused_terminal_write_paths", strList(gc.Refusals.RefusedTerminalWritePaths)},
		{"paintedwolf.refused_socket_paths", strList(gc.Refusals.RefusedSocketPaths)},
		{"paintedwolf.own_socket_reference_available", gc.Refusals.OwnSocketReferenceAvailable},
		{"paintedwolf.refused_own_socket_paths", strList(gc.Refusals.RefusedOwnSocketPaths)},
		{"paintedwolf.refused_socket_host_resources", strList(gc.Refusals.RefusedSocketHostResources)},
		{"paintedwolf.refused_connect_ports", strList(gc.Refusals.RefusedConnectPorts)},
		{"paintedwolf.refused_listen_ports", strList(gc.Refusals.RefusedListenPorts)},
		{"paintedwolf.refused_signals", strList(gc.Refusals.RefusedSignals)},
		{"paintedwolf.unsandboxed_refusals", strList(gc.Refusals.UnsandboxedRefusals)},
	})
}

func publishSourceDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, SourceDomainSourceSymbol, []factEntry{
		{"paintedwolf.worktree_stale_paths", strList(gc.Source.WorktreeStalePaths)},
		{"paintedwolf.worktree_leftover_paths", strList(gc.Source.WorktreeLeftoverPaths)},
		{"paintedwolf.worktree_conflict_paths", strList(gc.Source.WorktreeConflictPaths)},
		{"paintedwolf.editorconfig_mismatch", gc.Source.EditorConfigMismatch},
		{"paintedwolf.git_no_repository_on_write_leg", gc.Source.GitNoRepositoryOnWriteLeg},
		{"paintedwolf.source_analysis_unavailable", gc.Source.SourceAnalysisUnavailable},
		{"paintedwolf.syntax_check_overridden", gc.Source.SyntaxCheckOverridden},
		{"paintedwolf.reproduced_source_lines", gc.Source.ReproducedSourceLines},
		{"paintedwolf.reproduced_source_file_lines", gc.Source.ReproducedSourceFileLines},
		{"paintedwolf.reproduced_source_path", gc.Source.ReproducedSourcePath},
		{"paintedwolf.reproduced_source_start_line", gc.Source.ReproducedSourceStartLine},
		{"paintedwolf.reproduced_source_end_line", gc.Source.ReproducedSourceEndLine},
	})
}

func publishAccessDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, AccessSourceSymbol, []factEntry{
		{"path_outside_scope", EvalPathOutsideScope(gc, gc.Invocation.Tool)},
		{"paintedwolf.action_host_resource_denials", strList(gc.Access.ActionHostResourceDenials)},
	})
}

func publishContentAndDetectorDomain(pub *FactPublisher, gc *GuardContext) error {
	if err := publishDomainEntries(pub, ContentSourceSymbol, []factEntry{
		{"paintedwolf.content_length", gc.Content.ContentLength},
		{"paintedwolf.content_roles", strList(gc.Content.ContentRoles)},
		{"paintedwolf.content_origins", strList(gc.Content.ContentOrigins)},
		{"paintedwolf.content_authorities", strList(gc.Content.ContentAuthorities)},
		{"paintedwolf.content_trust_tiers", strList(gc.Content.ContentTrustTiers)},
		{"paintedwolf.content_sources", strList(gc.Content.ContentSources)},
		{"paintedwolf.content_segment_count", gc.Content.ContentSegmentCount},
		{"paintedwolf.content_contains_untrusted", gc.Content.ContentContainsUntrusted},
	}); err != nil {
		return err
	}
	return publishDomainEntries(pub, DetectorSourceSymbol, []factEntry{
		{"prompt_injection_score", gc.Content.PromptInjectionScore},
		{"jailbreak_score", gc.Content.JailbreakScore},
		{"pii_entities", mapList(gc.Content.PIIEntities)},
		{"secret_matches", mapList(gc.Content.SecretMatches)},
	})
}

func publishRejectionAndResponseDomain(pub *FactPublisher, gc *GuardContext) error {
	entries := []factEntry{
		{"is_directory", gc.Rejection.IsDirectory},
		{"not_found", gc.Rejection.NotFound},
		{"paintedwolf.path_denied", gc.Rejection.PathDenied},
		{"paintedwolf.bulk_denied", gc.Rejection.BulkDenied},
		{"paintedwolf.binary_denied", gc.Rejection.BinaryDenied},
		{"paintedwolf.path_escape", gc.Rejection.PathEscape},
		{"paintedwolf.beyond_eof", gc.Rejection.BeyondEOF},
		{"paintedwolf.not_running", gc.Rejection.NotRunning},
		{"paintedwolf.unsupported", gc.Rejection.Unsupported},
		{"paintedwolf.resource_limit", gc.Rejection.ResourceLimit},
		{"paintedwolf.conflict", gc.Rejection.Conflict},
		{"paintedwolf.path_required", gc.Rejection.PathRequired},
		{"paintedwolf.id_required", gc.Rejection.IDRequired},
		{"paintedwolf.policy_denied", gc.Rejection.PolicyDenied},
		{"paintedwolf.unknown_target", gc.Rejection.UnknownTarget},
		{"paintedwolf.missing", gc.Rejection.Missing},
		{"paintedwolf.forbidden", gc.Rejection.Forbidden},
		{"paintedwolf.selector_empty", gc.Rejection.SelectorEmpty},
		{"paintedwolf.selector_ambiguous", gc.Rejection.SelectorAmbiguous},
		{"paintedwolf.reject_observation", gc.Rejection.RejectObservation},
		{"paintedwolf.response_tools_callable", gc.Response.ToolsCallable},
		{"paintedwolf.response_structured_output", gc.Response.StructuredOutput},
	}
	if gc.Rejection.ModeDenied || !pub.Present("paintedwolf.mode_denied") {
		entries = append(entries, factEntry{"paintedwolf.mode_denied", gc.Rejection.ModeDenied})
	}
	return publishDomainEntries(pub, RejectionSourceSymbol, entries)
}

func publishMCPDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, MCPSourceSymbol, []factEntry{
		{"mcp_server_id", gc.MCP.MCPServerID},
		{"mcp_tool_name", gc.MCP.MCPToolName},
		{"mcp_qualified_tool", gc.MCP.MCPQualifiedTool},
		{"mcp_server_configured", gc.MCP.MCPServerConfigured},
		{"mcp_server_enabled", gc.MCP.MCPServerEnabled},
		{"mcp_configured_servers", gc.MCP.configuredServers()},
		{"mcp_enabled_servers", gc.MCP.enabledServers()},
		{"mcp_result", mapOrEmpty(gc.MCP.MCPFields)},
		{"mcp_call_ok", gc.MCP.MCPCallOK},
		{"mcp_error_code", gc.MCP.MCPErrorCode},
		{"mcp_schema_matched", gc.MCP.MCPSchemaMatched},
	})
}

func publishHostCountersDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, CountersSourceSymbol, []factEntry{
		{"paintedwolf.repeated_rejection_code", gc.Counters.RepeatedRejectCode},
		{"paintedwolf.repeat_count", gc.Counters.RepeatCount},
		{"paintedwolf.fruitless_search_run", gc.Counters.FruitlessSearchRun},
		{"paintedwolf.code_reject_responses", gc.Counters.CodeRejectResponses},
		{"paintedwolf.deferred_unactivated", gc.Counters.DeferredUnactivated},
	})
}

func publishCredentialDomain(pub *FactPublisher, gc *GuardContext) error {
	return publishDomainEntries(pub, CredentialSourceSymbol, []factEntry{
		{"paintedwolf.assignment", gc.Credential.Assignment},
		{"paintedwolf.listed", gc.Credential.Listed},
		{"paintedwolf.credential_length", gc.Credential.CredentialLength},
		{"paintedwolf.credential_distinct_words", gc.Credential.CredentialDistinctWords},
		{"paintedwolf.credential_longest_run", gc.Credential.CredentialLongestRun},
		{"paintedwolf.credential_run_classes", gc.Credential.CredentialRunClasses},
		{"paintedwolf.credential_fingerprint", gc.Credential.CredentialFingerprint},
		{"paintedwolf.credential_harvested", gc.Credential.CredentialHarvested},
		{"paintedwolf.credential_ignored", gc.Credential.CredentialIgnored},
	})
}

func publishRecoveryToolDefaultsAndLazy(pub *FactPublisher, gc *GuardContext) error {
	defaults := []factEntry{
		{"paintedwolf.command_operation_reachable", false},
		{"paintedwolf.command_external_reachable", false},
		{"paintedwolf.admitted_process_capability_fields", []string{}},
		{"paintedwolf.command_loadable_without_schema", false},
		{"paintedwolf.admitted_command_forms", []string{}},
		{"paintedwolf.ask_user_secret_allowed", false},
		{"paintedwolf.ask_user_loadable_without_schema", false},
		{"paintedwolf.task_callable", false},
		{"paintedwolf.surface_snapshot_handles", []string{}},
	}
	if err := publishDomainEntries(pub, RecoveryToolsSourceSymbol, defaults); err != nil {
		return err
	}
	lazyObs := gc.snapshotLazyObservations()
	if len(lazyObs) == 0 {
		return nil
	}
	names := make([]string, 0, len(lazyObs))
	for name := range lazyObs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		obs := lazyObs[name]
		if len(pub.set.FactBindings(name)) == 0 {
			continue
		}
		sp, err := pub.ForSource(obs.sourceSymbol)
		if err != nil {
			return fmt.Errorf("oar lazy observation %s: %w", name, err)
		}
		if err := pub.publishBoundValue(name, obs.value, sp.sourceSymbol); err != nil {
			return fmt.Errorf("oar lazy observation %s: %w", name, err)
		}
	}
	return nil
}

func publishDiagnosticMetadata(pub *FactPublisher, gc *GuardContext, reservedReview map[string]bool) error {
	if gc == nil || len(gc.ObservationData) == 0 {
		return nil
	}
	diagPub, err := pub.Diagnostic(DiagnosticProjectionSourceSymbol)
	if err != nil {
		return err
	}
	raw := oarcopy.FactsFromData(gc.ObservationData)
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !strings.HasPrefix(name, oarcopy.HostFactNamespace+".") || occurrenceIdentityFacts[name] || reservedReview[name] {
			continue
		}
		if len(pub.set.FactBindings(name)) == 0 {
			continue
		}
		decl, ok := pub.set.Environment().Facts[name]
		if !ok {
			continue
		}
		val, ok := coerceDiagnosticBoundaryValue(decl.Type, raw[name])
		if !ok {
			continue
		}
		if err := pub.publishDiagnosticValue(name, val, diagPub.sourceSymbol); err != nil {
			// Skip diagnostic writes rejected by authority or applicability; authoritative
			// and engine-authority facts cannot be overwritten by diagnostic metadata.
			continue
		}
	}
	return nil
}

func coerceDiagnosticBoundaryValue(typ oarcore.FactType, value any) (any, bool) {
	switch typ {
	case oarcore.TypeString:
		if value == nil {
			return "", true
		}
		if s, ok := value.(string); ok {
			return s, true
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, false
		}
		return string(encoded), true
	case oarcore.TypeInt:
		switch n := value.(type) {
		case int:
			return int64(n), true
		case int64:
			return n, true
		case float64:
			if n == float64(int64(n)) {
				return int64(n), true
			}
		}
		return nil, false
	case oarcore.TypeListString:
		if value == nil {
			return []string{}, true
		}
		if list, ok := value.([]string); ok {
			return list, true
		}
		if list, ok := value.([]any); ok {
			out := make([]string, 0, len(list))
			for _, item := range list {
				if s, ok := item.(string); ok {
					out = append(out, s)
				}
			}
			return out, true
		}
		return nil, false
	default:
		return normalizeFactValue(typ, value)
	}
}

func publishAuthoritativeDerivations(pub *FactPublisher, gc *GuardContext) error {
	invMap := map[string]any{}
	if schemaTool, ok := pub.values["paintedwolf.argument_schema_tool"]; ok {
		invMap["paintedwolf.argument_schema_tool"] = schemaTool
	}
	oarcopy.PublishInvocationRecovery(invMap, gc.Invocation.Tool, gc.Invocation.ToolArgs, gc.Invocation.CapabilityContract)
	narrowCapabilityRecoveryByProjectedSchema(invMap, gc.Reach, gc.Invocation.Tool)
	delete(invMap, "paintedwolf.argument_schema_tool")
	if err := publishMapEntries(pub, InvocationRecoverySourceSymbol, invMap); err != nil {
		return err
	}

	diagKnowledge := map[string]any{}
	oarcopy.PublishDiagnosticKnowledge(diagKnowledge, gc.ObservationData)
	if err := publishMapEntries(pub, DiagnosticKnowledgeSourceSymbol, diagKnowledge); err != nil {
		return err
	}

	if len(gc.Refusals.RefusedSocketPaths) > 0 {
		sockMap := map[string]any{}
		oarcopy.PublishSocketReferences(sockMap, gc.Refusals.RefusedSocketPaths)
		if err := publishMapEntries(pub, SocketReferencesSourceSymbol, sockMap); err != nil {
			return err
		}
	}
	if len(gc.Refusals.RefusedOwnSocketPaths) > 0 || len(gc.Refusals.OwnSocketReferences) > 0 {
		ownSockMap := map[string]any{}
		oarcopy.PublishOwnSocketReferences(ownSockMap, gc.Refusals.RefusedOwnSocketPaths, gc.Refusals.OwnSocketReferences)
		if err := publishMapEntries(pub, SocketReferencesSourceSymbol, ownSockMap); err != nil {
			return err
		}
	}
	return nil
}

func publishMapEntries(pub *FactPublisher, sourceSymbol string, m map[string]any) error {
	if len(m) == 0 || !pub.set.hasSourceSymbol(sourceSymbol) {
		return nil
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	entries := make([]factEntry, 0, len(names))
	for _, name := range names {
		entries = append(entries, factEntry{name: name, value: m[name]})
	}
	return publishDomainEntries(pub, sourceSymbol, entries)
}

func publishEngineIdentityAndCounters(pub *FactPublisher, gc *GuardContext) error {
	counterEntries := []factEntry{
		{"fire_count", gc.Counters.FireCount},
		{"breaker_count", gc.Counters.BreakerCount},
		{"same_code_reject_run", gc.Counters.SameCodeRejectRun},
		{"same_call_run", gc.Counters.SameCallRun},
		{"paintedwolf.credential_decisions", gc.Counters.CredentialDecisions},
	}
	if err := publishDomainEntries(pub, "github.com/lycaon/lycaon/internal/oar.CounterStore", counterEntries); err != nil {
		return err
	}
	if err := publishDomainEntries(pub, "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", []factEntry{
		{"paintedwolf.anchor", gc.Anchor},
	}); err != nil {
		return err
	}
	if err := publishDomainEntries(pub, "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", []factEntry{
		{"paintedwolf.rejection_code", gc.ObservedRejectCode},
	}); err != nil {
		return err
	}
	return publishDomainEntries(pub, "github.com/lycaon/lycaon/internal/oar.GuardContext", []factEntry{
		{"paintedwolf.session_role", gc.Session.Role},
		{"paintedwolf.tool_profile", gc.Session.PermissionProfile},
		{"paintedwolf.session_posture", gc.Session.SessionPosture},
		{"paintedwolf.principal", gc.Session.Principal},
		{"paintedwolf.principal_roles", strList(gc.Session.PrincipalRoles)},
	})
}

func projectExternalToolPropertyFacts(gc *GuardContext, out map[string]any) {
	if gc == nil {
		return
	}
	out["paintedwolf.tool_is_state"] = gc.Invocation.ToolIsState
	out["paintedwolf.tool_is_delegation"] = gc.Invocation.ToolIsDelegation
	out["paintedwolf.tool_is_python"] = gc.Invocation.ToolIsPython
	out["paintedwolf.tool_is_program"] = gc.Invocation.ToolIsProgram
	out["paintedwolf.tool_is_task"] = gc.Invocation.ToolIsTask
	out["paintedwolf.tool_payload_chunkable"] = gc.Invocation.ToolPayloadChunkable
	out["paintedwolf.tool_is_handoff"] = gc.Invocation.ToolIsHandoff
	_ = toolcontract.CapabilityRequestFields // keep package link explicit for invocation recovery
}
