package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func refusalsDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: RefusalsSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: RefusalsSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar("paintedwolf.ordinary_write_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWritePaths) }),
		bindScalar("paintedwolf.ordinary_write_grants", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWriteGrants) }),
		bindScalar("paintedwolf.refused_write_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWritePaths) }),
		bindScalar("paintedwolf.refused_write_grants", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWriteGrants) }),
		bindScalar("paintedwolf.refused_read_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadPaths) }),
		bindScalar("paintedwolf.optional_read_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OptionalReadPaths) }),
		bindScalar("paintedwolf.refused_read_grants", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadGrants) }),
		bindScalar("paintedwolf.refused_multiple_read_grants", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return len(gc.Refusals.RefusedReadGrants) > 1 }),
		bindScalar("paintedwolf.refused_credential_store_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedCredentialStorePaths) }),
		bindScalar("paintedwolf.refused_terminal_read_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalReadPaths) }),
		bindScalar("paintedwolf.refused_terminal_write_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalWritePaths) }),
		bindScalar("paintedwolf.refused_socket_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketPaths) }),
		bindScalar("paintedwolf.own_socket_reference_available", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Refusals.OwnSocketReferenceAvailable }),
		bindScalar("paintedwolf.refused_own_socket_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedOwnSocketPaths) }),
		bindScalar("paintedwolf.refused_socket_host_resources", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketHostResources) }),
		bindScalar("paintedwolf.refused_connect_ports", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedConnectPorts) }),
		bindScalar("paintedwolf.refused_listen_ports", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedListenPorts) }),
		bindScalar("paintedwolf.refused_signals", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSignals) }),
		bindScalar("paintedwolf.unsandboxed_refusals", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.UnsandboxedRefusals) }),
		bindScalar("paintedwolf.refused_capability_families", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Refusals.capabilityFamilyCount() }),
	}
}

func sourceDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar("paintedwolf.worktree_stale_paths", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeStalePaths) }),
		bindScalar("paintedwolf.worktree_leftover_paths", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeLeftoverPaths) }),
		bindScalar("paintedwolf.worktree_conflict_paths", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeConflictPaths) }),
		bindScalar("paintedwolf.editorconfig_mismatch", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.EditorConfigMismatch }),
		bindScalar("paintedwolf.git_no_repository_on_write_leg", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.GitNoRepositoryOnWriteLeg }),
		bindScalar("paintedwolf.source_analysis_unavailable", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SourceAnalysisUnavailable }),
		bindScalar("paintedwolf.syntax_check_overridden", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SyntaxCheckOverridden }),
		bindScalar("paintedwolf.reproduced_source_lines", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceLines }),
		bindScalar("paintedwolf.reproduced_source_file_lines", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceFileLines }),
		bindScalar("paintedwolf.reproduced_source_path", oarcore.TypeString, "", srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Source.ReproducedSourcePath }),
		bindScalar("paintedwolf.reproduced_source_start_line", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceStartLine }),
		bindScalar("paintedwolf.reproduced_source_end_line", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceEndLine }),
	}
}

func accessDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: AccessSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: AccessSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar("path_outside_scope", oarcore.TypeBool, oarcopy.ProfileFilesystem, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return EvalPathOutsideScope(gc, gc.Invocation.Tool) }),
		bindScalar("paintedwolf.action_host_resource_denials", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Access.ActionHostResourceDenials) }),
	}
}

func contentAndDetectorDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: ContentSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ContentSourceSymbol, Kind: SourcePureDerivation}
	srcDet := FactSource{Symbol: DetectorSourceSymbol, Kind: SourceDetector}
	return []domainFactBinding{
		// Explicit presence distinguishes empty observed content (0) from unset content.
		bindOptionalScalar("paintedwolf.content_length", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (int64, bool) {
				if gc.Content.ContentSet || gc.Content.ContentLength > 0 {
					return gc.Content.ContentLength, true
				}
				return 0, false
			}),
		bindScalar("paintedwolf.content_roles", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentRoles) }),
		bindScalar("paintedwolf.content_origins", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentOrigins) }),
		bindScalar("paintedwolf.content_authorities", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentAuthorities) }),
		bindScalar("paintedwolf.content_trust_tiers", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentTrustTiers) }),
		bindScalar("paintedwolf.content_sources", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentSources) }),
		bindScalar("paintedwolf.content_segment_count", oarcore.TypeInt, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Content.ContentSegmentCount }),
		bindScalar("paintedwolf.content_contains_untrusted", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Content.ContentContainsUntrusted }),
		bindScalar("paintedwolf.json_unescaped_newline", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnescapedNewline
			}),
		bindScalar("paintedwolf.json_unexpected_end", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnexpectedEnd
			}),
		bindScalar("paintedwolf.json_invalid_escape", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticInvalidEscape
			}),
		bindScalar("prompt_injection_score", oarcore.TypeDouble, oarcopy.ProfileContentSafety, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.PromptInjectionScore }),
		bindScalar("jailbreak_score", oarcore.TypeDouble, oarcopy.ProfileContentSafety, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.JailbreakScore }),
		bindScalar("pii_entities", oarcore.TypeListMap, oarcopy.ProfileContentSafety, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.PIIEntities) }),
		bindScalar("secret_matches", oarcore.TypeListMap, oarcopy.ProfileContentSafety, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.SecretMatches) }),
	}
}

func rejectionAndResponseDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: RejectionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar("is_directory", oarcore.TypeBool, oarcopy.ProfileFilesystem, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IsDirectory }),
		bindScalar("not_found", oarcore.TypeBool, oarcopy.ProfileFilesystem, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotFound }),
		bindScalar("paintedwolf.path_denied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathDenied }),
		bindScalar("paintedwolf.bulk_denied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BulkDenied }),
		bindScalar("paintedwolf.binary_denied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BinaryDenied }),
		// Explicit presence: when authoritative ModeDenied is false/unset, diagnostic
		// session_mode == "agent" may still supply it; when true, authoritative wins.
		bindOptionalScalar("paintedwolf.mode_denied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Rejection.ModeDenied }),
		bindScalar("paintedwolf.path_escape", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathEscape }),
		bindScalar("paintedwolf.beyond_eof", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BeyondEOF }),
		bindScalar("paintedwolf.not_running", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotRunning }),
		bindScalar("paintedwolf.unsupported", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Unsupported }),
		bindScalar("paintedwolf.resource_limit", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.ResourceLimit }),
		bindScalar("paintedwolf.conflict", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Conflict }),
		bindScalar("paintedwolf.path_required", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathRequired }),
		bindScalar("paintedwolf.id_required", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IDRequired }),
		bindScalar("paintedwolf.policy_denied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PolicyDenied }),
		bindScalar("paintedwolf.unknown_target", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.UnknownTarget }),
		bindScalar("paintedwolf.missing", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Missing }),
		bindScalar("paintedwolf.forbidden", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Forbidden }),
		bindScalar("paintedwolf.selector_empty", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorEmpty }),
		bindScalar("paintedwolf.selector_ambiguous", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorAmbiguous }),
		bindScalar("paintedwolf.reject_observation", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Rejection.RejectObservation }),
		bindScalar("paintedwolf.response_tools_callable", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.ToolsCallable }),
		bindScalar("paintedwolf.response_structured_output", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.StructuredOutput }),
	}
}

func mcpDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: MCPSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: MCPSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar("mcp_server_id", oarcore.TypeString, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPServerID }),
		bindScalar("mcp_tool_name", oarcore.TypeString, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPToolName }),
		bindScalar("mcp_qualified_tool", oarcore.TypeString, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPQualifiedTool }),
		bindScalar("mcp_server_configured", oarcore.TypeBool, oarcopy.ProfileMCP, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerConfigured }),
		bindScalar("mcp_server_enabled", oarcore.TypeBool, oarcopy.ProfileMCP, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerEnabled }),
		bindScalar("mcp_configured_servers", oarcore.TypeListString, oarcopy.ProfileMCP, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.configuredServers() }),
		bindScalar("mcp_enabled_servers", oarcore.TypeListString, oarcopy.ProfileMCP, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.enabledServers() }),
		bindScalar("mcp_call_ok", oarcore.TypeBool, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPCallOK }),
		bindScalar("mcp_error_code", oarcore.TypeString, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPErrorCode }),
		bindScalar("mcp_schema_matched", oarcore.TypeBool, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPSchemaMatched }),
		bindScalar("mcp_result", oarcore.TypeMap, oarcopy.ProfileMCP, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.MCP.MCPFields) }),
	}
}

func hostCounterDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: CountersSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar("paintedwolf.repeated_rejection_code", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Counters.RepeatedRejectCode }),
		bindScalar("paintedwolf.repeat_count", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.RepeatCount }),
		bindScalar("paintedwolf.fruitless_search_run", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.FruitlessSearchRun }),
		bindScalar("paintedwolf.code_reject_responses", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.CodeRejectResponses }),
		bindScalar("paintedwolf.deferred_unactivated", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.DeferredUnactivated }),
	}
}

func credentialDomainBindings() []domainFactBinding {
	credApp := FactApplicability{Anchors: []string{AnchorCredentialAssignment}}
	srcEvent := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: CredentialSourceSymbol, Kind: SourcePureDerivation}
	srcLedger := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar("paintedwolf.assignment", oarcore.TypeString, "", srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.Assignment }),
		bindScalar("paintedwolf.listed", oarcore.TypeBool, "", srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.Listed }),
		bindScalar("paintedwolf.credential_length", oarcore.TypeInt, "", srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLength }),
		bindScalar("paintedwolf.credential_distinct_words", oarcore.TypeInt, "", srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialDistinctWords }),
		bindScalar("paintedwolf.credential_longest_run", oarcore.TypeInt, "", srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLongestRun }),
		bindScalar("paintedwolf.credential_run_classes", oarcore.TypeInt, "", srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialRunClasses }),
		bindScalar("paintedwolf.credential_fingerprint", oarcore.TypeString, "", srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.CredentialFingerprint }),
		bindScalar("paintedwolf.credential_harvested", oarcore.TypeBool, "", srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialHarvested }),
		bindScalar("paintedwolf.credential_ignored", oarcore.TypeBool, "", srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialIgnored }),
	}
}

func engineIdentityDomainBindings() []domainFactBinding {
	srcCounter := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter}
	srcAnchor := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", Kind: SourceTypedEvent}
	srcReject := FactSource{Symbol: "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", Kind: SourceTypedEvent}
	srcGuard := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.GuardContext", Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar("fire_count", oarcore.TypeInt, "", srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.FireCount }),
		bindScalar("breaker_count", oarcore.TypeInt, "", srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.BreakerCount }),
		bindScalar("same_code_reject_run", oarcore.TypeInt, "", srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCodeRejectRun }),
		bindScalar("same_call_run", oarcore.TypeInt, "", srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCallRun }),
		bindScalar("paintedwolf.credential_decisions", oarcore.TypeInt, "", srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.CredentialDecisions }),
		bindScalar("paintedwolf.anchor", oarcore.TypeString, "", srcAnchor, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Anchor }),
		bindScalar("paintedwolf.rejection_code", oarcore.TypeString, "", srcReject, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.ObservedRejectCode.String() }),
		bindScalar("paintedwolf.session_role", oarcore.TypeString, "", srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.Role }),
		bindScalar("paintedwolf.tool_profile", oarcore.TypeString, "", srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.PermissionProfile }),
		bindScalar("paintedwolf.session_posture", oarcore.TypeString, "", srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.SessionPosture }),
		bindScalar("paintedwolf.principal", oarcore.TypeString, "", srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.Principal }),
		bindScalar("paintedwolf.principal_roles", oarcore.TypeListString, "", srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) []string { return strList(gc.Session.PrincipalRoles) }),
	}
}

func allTypedDomainBindings() []domainFactBinding {
	var all []domainFactBinding
	all = append(all, invocationDomainBindings()...)
	all = append(all, sessionDomainBindings()...)
	all = append(all, progressDomainBindings()...)
	all = append(all, workflowDomainBindings()...)
	all = append(all, workersDomainBindings()...)
	all = append(all, groundingDomainBindings()...)
	all = append(all, executionDomainBindings()...)
	all = append(all, refusalsDomainBindings()...)
	all = append(all, sourceDomainBindings()...)
	all = append(all, accessDomainBindings()...)
	all = append(all, contentAndDetectorDomainBindings()...)
	all = append(all, rejectionAndResponseDomainBindings()...)
	all = append(all, mcpDomainBindings()...)
	all = append(all, hostCounterDomainBindings()...)
	all = append(all, credentialDomainBindings()...)
	all = append(all, engineIdentityDomainBindings()...)
	return all
}

var hostTypedDomainBindings = allTypedDomainBindings()

func invocationRecoveryRegistrations() []BindingRegistration {
	srcCat := FactSource{Symbol: InvocationRecoverySourceSymbol, Kind: SourceCatalogProperty}
	srcDeriv := FactSource{Symbol: InvocationRecoverySourceSymbol, Kind: SourcePureDerivation}
	out := []BindingRegistration{
		ScalarBinding(NewFactKey[bool]("paintedwolf.command_surface", oarcore.TypeBool), srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[string]("paintedwolf.syntax_override_commands", oarcore.TypeString), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.argument_schema_matches_tool", oarcore.TypeBool), srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.capability_contract_known", oarcore.TypeBool), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[[]string]("paintedwolf.capability_request_fields", oarcore.TypeListString), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.supports_socket_paths", oarcore.TypeBool), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.supports_local_listen", oarcore.TypeBool), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.supports_loopback_connect", oarcore.TypeBool), srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}
	for _, field := range toolcontract.CapabilityRequestFields() {
		out = append(out,
			ScalarBinding(NewFactKey[bool]("paintedwolf.missing_capability_"+field, oarcore.TypeBool), srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		)
	}
	return out
}

func socketReferenceRegistrations() []BindingRegistration {
	src := FactSource{Symbol: SocketReferencesSourceSymbol, Kind: SourcePureDerivation}
	return []BindingRegistration{
		ScalarBinding(NewFactKey[string]("paintedwolf.socket_path_references", oarcore.TypeString), src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[string]("paintedwolf.socket_url_references", oarcore.TypeString), src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[string]("paintedwolf.own_socket_path_references", oarcore.TypeString), src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[string]("paintedwolf.own_socket_url_references", oarcore.TypeString), src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
	}
}

func diagnosticKnowledgeRegistrations() []BindingRegistration {
	src := FactSource{Symbol: DiagnosticKnowledgeSourceSymbol, Kind: SourcePureDerivation}
	return []BindingRegistration{
		ScalarBinding(NewFactKey[bool]("paintedwolf.revision_change_observed", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.limit_observation_known", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.glob_limit_known", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.background_limit_known", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.awaited_capacity_known", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(NewFactKey[bool]("paintedwolf.failure_count_known", oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}
}

func nextStepsRegistration() BindingRegistration {
	return ScalarBinding(
		NewFactKey[string](NextStepsFact, oarcore.TypeString),
		FactSource{Symbol: NextStepsSourceSymbol, Kind: SourcePureDerivation},
		allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
	)
}

func recoveryToolsDomainRegistrations() []BindingRegistration {
	src := FactSource{Symbol: RecoveryToolsSourceSymbol, Kind: SourceCatalogProperty}
	boolReg := func(name string) BindingRegistration {
		return ScalarBinding(NewFactKey[bool](name, oarcore.TypeBool), src, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative)
	}
	strReg := func(name string) BindingRegistration {
		return ScalarBinding(NewFactKey[string](name, oarcore.TypeString), src, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative)
	}
	listReg := func(name string) BindingRegistration {
		return ScalarBinding(NewFactKey[[]string](name, oarcore.TypeListString), src, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative)
	}
	out := []BindingRegistration{
		listReg("paintedwolf.offered_tools"),
		boolReg("paintedwolf.command_operation_reachable"),
		boolReg("paintedwolf.command_external_reachable"),
		listReg("paintedwolf.admitted_process_capability_fields"),
		boolReg("paintedwolf.command_loadable_without_schema"),
		listReg("paintedwolf.admitted_command_forms"),
		boolReg("paintedwolf.ask_user_secret_allowed"),
		boolReg("paintedwolf.ask_user_loadable_without_schema"),
		boolReg("paintedwolf.task_callable"),
		listReg("paintedwolf.surface_snapshot_handles"),
		strReg("paintedwolf.command_loader_call"),
		strReg("paintedwolf.uncompressed_reader_call"),
		listReg("paintedwolf.admitted_stream_edit_forms"),
		boolReg("paintedwolf.stream_edit_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_archive_forms"),
		strReg("paintedwolf.archive_unzip_stream_call"),
		strReg("paintedwolf.archive_tar_list_call"),
		strReg("paintedwolf.archive_tar_extract_call"),
		boolReg("paintedwolf.archive_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_mutation_forms"),
		boolReg("paintedwolf.mutation_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_secret_config_forms"),
		strReg("paintedwolf.secret_jq_edit_call"),
		boolReg("paintedwolf.secret_external_command_admitted"),
		boolReg("paintedwolf.secret_variable_admitted"),
		boolReg("paintedwolf.secret_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_source_read_forms"),
		boolReg("paintedwolf.source_read_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_range_read_forms"),
		boolReg("paintedwolf.range_read_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_text_search_forms"),
		boolReg("paintedwolf.text_search_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_file_read_forms"),
		boolReg("paintedwolf.file_read_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_raw_read_forms"),
		boolReg("paintedwolf.raw_read_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_large_read_forms"),
		boolReg("paintedwolf.large_read_forms_loadable_without_schema"),
		listReg("paintedwolf.admitted_read_addressing_forms"),
		strReg("paintedwolf.read_symbol_call"),
		strReg("paintedwolf.read_range_call"),
		listReg("paintedwolf.read_window_calls"),
		boolReg("paintedwolf.read_addressing_forms_loadable_without_schema"),
		boolReg("paintedwolf.command_jq_edit_reachable"),
		boolReg("paintedwolf.command_git_config_reachable"),
		boolReg("paintedwolf.command_wc_reachable"),
		boolReg("paintedwolf.command_tee_reachable"),
		boolReg("paintedwolf.command_sed_reachable"),
		boolReg("paintedwolf.command_find_reachable"),
		boolReg("paintedwolf.command_grep_reachable"),
		boolReg("paintedwolf.command_repo_map_reachable"),
	}
	for _, fact := range CanCallFacts() {
		out = append(out, boolReg(oarcopy.HostFactNamespace+"."+fact))
	}
	return out
}

// diagnosticProjectionRegistrations derives diagnostic membership exclusively from
// host facts explicitly declared with diagnostic: true in oar-profile.yaml.
// Omitting an authoritative registration never opens a diagnostic fallback route.
func diagnosticProjectionRegistrations(decl *EngineDeclaration, env *oarcore.Environment) []BindingRegistration {
	if env == nil || !isPaintedWolfHost(decl) {
		return nil
	}
	out := make([]BindingRegistration, 0, len(decl.HostFacts)+1)
	for _, f := range decl.HostFacts {
		if !f.Diagnostic {
			continue
		}
		factDecl, ok := env.Facts[f.Name]
		if !ok {
			continue
		}
		out = append(out, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          f.Name,
			FactType:      factDecl.Type,
			Source:        FactSource{Symbol: DiagnosticProjectionSourceSymbol, Kind: SourceDiagnostic},
			Applicability: allAnchorsApp,
			Capture:       CaptureOccurrence,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityDiagnostic,
		})
	}
	// paintedwolf.assignment is authoritative at AnchorCredentialAssignment and
	// diagnostic at all other declared anchors (disjoint anchor applicability).
	_, sortedAnchors := declaredEnvironmentAnchors(env)
	nonCredAnchors := make([]string, 0, len(sortedAnchors))
	for _, a := range sortedAnchors {
		if a != AnchorCredentialAssignment {
			nonCredAnchors = append(nonCredAnchors, a)
		}
	}
	if _, declared := env.Facts["paintedwolf.assignment"]; declared && len(nonCredAnchors) > 0 {
		out = append(out, BindingRegistration{
			Kind:          BindingKindFact,
			Name:          "paintedwolf.assignment",
			FactType:      oarcore.TypeString,
			Source:        FactSource{Symbol: DiagnosticProjectionSourceSymbol, Kind: SourceDiagnostic},
			Applicability: FactApplicability{Anchors: nonCredAnchors},
			Capture:       CaptureOccurrence,
			Absence:       AbsenceZeroDefault,
			Authority:     AuthorityDiagnostic,
		})
	}
	return out
}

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
