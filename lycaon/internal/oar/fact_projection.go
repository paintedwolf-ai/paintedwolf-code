package oar

import (
	"fmt"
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

// ProjectActivation projects gc through the validated FactPublisher for its
// captured declaration and returns the flat activation map.
func ProjectActivation(gc *GuardContext) (map[string]any, error) {
	return activationWithDeclaration(gc, gc.effectiveDeclaration())
}

func activationWithDeclaration(gc *GuardContext, decl *EngineDeclaration) (map[string]any, error) {
	_, out, err := publishOccurrence(gc, decl)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func publishOccurrence(gc *GuardContext, decl *EngineDeclaration) (*FactPublisher, map[string]any, error) {
	if gc == nil {
		gc = NewGuardContext()
	}
	if decl == nil {
		decl = InstalledEngineDeclaration()
	}
	bindings, err := decl.HostBindingSet()
	if err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	var pub *FactPublisher
	if strings.TrimSpace(gc.Anchor) != "" {
		pub, err = bindings.NewPublisher(EvaluationContext{
			Anchor:      gc.Anchor,
			SessionRole: gc.Session.Role,
			Guard:       gc,
		})
	} else {
		pub, err = bindings.NewContextFreePublisher(gc.Session.Role, gc)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	reservedReview := reservedReviewFactNames(decl)
	// Publish diagnostic metadata first at AuthorityDiagnostic so authoritative
	// domains and engine identity/counters always supersede it.
	if err := publishDiagnosticMetadata(pub, gc, decl, reservedReview); err != nil {
		return nil, nil, err
	}
	if err := publishTypedDomainBindings(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if err := publishRecoveryToolDefaultsAndLazy(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if err := publishAuthoritativeDerivations(pub, gc, decl); err != nil {
		return nil, nil, err
	}
	if gc.FromScenario {
		if err := publishFixtureObservations(pub, gc, decl, reservedReview); err != nil {
			return nil, nil, err
		}
	}
	if err := publishTypedReviewFactsOnPublisher(gc, pub, reservedReview); err != nil {
		return nil, nil, err
	}
	if err := pub.ValidateRequired(); err != nil {
		return nil, nil, fmt.Errorf("oar activation: %w", err)
	}
	projected := pub.Project()
	return pub, projected, nil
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
