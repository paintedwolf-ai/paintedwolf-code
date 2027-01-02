package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func refusalsDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: RefusalsSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: RefusalsSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(KeyOrdinaryWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWritePaths) }),
		bindScalar(KeyOrdinaryWriteGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWriteGrants) }),
		bindScalar(KeyRefusedWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWritePaths) }),
		bindScalar(KeyRefusedWriteGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWriteGrants) }),
		bindScalar(KeyRefusedReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadPaths) }),
		bindScalar(KeyOptionalReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OptionalReadPaths) }),
		bindScalar(KeyRefusedReadGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadGrants) }),
		bindScalar(KeyRefusedMultipleReadGrants, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return len(gc.Refusals.RefusedReadGrants) > 1 }),
		bindScalar(KeyRefusedCredentialStorePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedCredentialStorePaths) }),
		bindScalar(KeyRefusedTerminalReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalReadPaths) }),
		bindScalar(KeyRefusedTerminalWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalWritePaths) }),
		bindScalar(KeyRefusedOneUseTempPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedOneUseTempPaths) }),
		bindScalar(KeyRefusedRecoveryPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedRecoveryPaths) }),
		bindScalar(KeyRefusedRulePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedRulePaths) }),
		bindScalar(KeyRefusedPathRules, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedPathRules) }),
		bindScalar(KeyRefusedProjectRule, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Refusals.RefusedProjectRule }),
		bindScalar(KeyRefusedProjectRuleMessage, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Refusals.RefusedProjectRuleMessage }),
		bindScalar(KeyRefusedProjectRuleFile, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Refusals.RefusedProjectRuleFile }),
		bindScalar(KeyLeftOutDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.LeftOutDenied) }),
		bindScalar(KeyLeftOutAsked, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.LeftOutAsked) }),
		bindScalar(KeyLeftOutRules, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.LeftOutRules) }),
		bindScalar(KeyLeftOutMore, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Refusals.LeftOutMore }),
		bindScalar(KeyRefusedProjectFolders, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedProjectFolders) }),
		bindScalar(KeyMadeProjectFolders, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.MadeProjectFolders) }),
		bindScalar(KeyUnfinishedClones, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.UnfinishedClones) }),
		bindScalar(KeyRefusedSocketPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketPaths) }),
		bindScalar(KeyOwnSocketReferenceAvailable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Refusals.OwnSocketReferenceAvailable }),
		bindScalar(KeyRefusedOwnSocketPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedOwnSocketPaths) }),
		bindScalar(KeyRefusedSocketHostResources, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketHostResources) }),
		bindScalar(KeyApprovedSocketPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.ApprovedSocketPaths) }),
		bindScalar(KeyRefusedConnectPorts, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedConnectPorts) }),
		bindScalar(KeyRefusedListenPorts, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedListenPorts) }),
		bindScalar(KeyRefusedListenAnyPort, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Refusals.RefusedListenAnyPort }),
		bindScalar(KeyRefusedSignals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSignals) }),
		bindScalar(KeyUnsandboxedRefusals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.UnsandboxedRefusals) }),
		bindScalar(KeyApprovedWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.ApprovedWritePaths) }),
		bindScalar(KeyApprovedReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.ApprovedReadPaths) }),
		bindScalar(KeyDeclinedWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.DeclinedWritePaths) }),
		bindScalar(KeyDeclinedReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.DeclinedReadPaths) }),
		bindScalar(KeyPendingWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.PendingWritePaths) }),
		bindScalar(KeyPendingReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.PendingReadPaths) }),
		bindScalar(KeyRefusedNestedSandboxProcesses, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedNestedSandboxProcesses) }),
		bindScalar(KeyRefusedCapabilityFamilies, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Refusals.capabilityFamilyCount() }),
	}
}

func sourceDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(KeyWorktreeStalePaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeStalePaths) }),
		bindScalar(KeyWorktreeLeftoverPaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeLeftoverPaths) }),
		bindScalar(KeyWorktreeConflictPaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeConflictPaths) }),
		bindScalar(KeyEditorconfigMismatch, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.EditorConfigMismatch }),
		bindScalar(KeyGitNoRepositoryOnWriteLeg, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.GitNoRepositoryOnWriteLeg }),
		bindScalar(KeySyntaxCheckReported, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SyntaxChecked }),
		bindScalar(KeyEditUnmatched, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.EditUnmatched }),
		bindScalar(KeyUnreadChangeReplaced, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.UnreadChangeReplaced }),
		bindScalar(KeySaveRemainderLeft, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SaveRemainderLeft }),
		bindScalar(KeyReproducedSourceLines, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceLines }),
		bindScalar(KeyReproducedSourceFileLines, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceFileLines }),
		bindScalar(KeyReproducedSourcePath, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Source.ReproducedSourcePath }),
		bindScalar(KeyReproducedSourceStartLine, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceStartLine }),
		bindScalar(KeyReproducedSourceEndLine, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceEndLine }),
	}
}

func accessDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: AccessSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: AccessSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(KeyPathOutsideScope, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return EvalPathOutsideScope(gc, gc.Invocation.Tool) }),
		bindScalar(KeyActionHostResourceDenials, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Access.ActionHostResourceDenials) }),
	}
}

func contentAndDetectorDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: ContentSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ContentSourceSymbol, Kind: SourcePureDerivation}
	srcDet := FactSource{Symbol: DetectorSourceSymbol, Kind: SourceDetector}
	return []domainFactBinding{
		// Explicit presence distinguishes empty observed content (0) from unset content.
		bindOptionalScalar(KeyContentLength, srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (int64, bool) {
				if gc.Content.ContentSet || gc.Content.ContentLength > 0 {
					return gc.Content.ContentLength, true
				}
				return 0, false
			}),
		bindScalar(KeyContentRoles, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentRoles) }),
		bindScalar(KeyContentOrigins, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentOrigins) }),
		bindScalar(KeyContentAuthorities, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentAuthorities) }),
		bindScalar(KeyContentTrustTiers, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentTrustTiers) }),
		bindScalar(KeyContentSources, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentSources) }),
		bindScalar(KeyContentSegmentCount, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Content.ContentSegmentCount }),
		bindScalar(KeyContentContainsUntrusted, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Content.ContentContainsUntrusted }),
		bindScalar(KeyJsonUnescapedNewline, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnescapedNewline
			}),
		bindScalar(KeyJsonUnexpectedEnd, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnexpectedEnd
			}),
		bindScalar(KeyJsonInvalidEscape, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticInvalidEscape
			}),
		bindScalar(KeyPromptInjectionScore, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.PromptInjectionScore }),
		bindScalar(KeyJailbreakScore, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.JailbreakScore }),
		bindScalar(KeyPiiEntities, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.PIIEntities) }),
		bindScalar(KeySecretMatches, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.SecretMatches) }),
	}
}

func rejectionAndResponseDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: RejectionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(KeyIsDirectory, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IsDirectory }),
		bindScalar(KeyNotFound, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotFound }),
		bindScalar(KeyPathDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathDenied }),
		bindScalar(KeyBulkDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BulkDenied }),
		bindScalar(KeyBinaryDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BinaryDenied }),
		// Explicit presence: when authoritative ModeDenied is false/unset, diagnostic
		// session_mode == "agent" may still supply it; when true, authoritative wins.
		bindOptionalScalar(KeyModeDenied, src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Rejection.ModeDenied }),
		bindScalar(KeyPathEscape, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathEscape }),
		bindScalar(KeyNotRunning, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotRunning }),
		bindScalar(KeyUnsupported, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Unsupported }),
		bindScalar(KeyResourceLimit, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.ResourceLimit }),
		bindScalar(KeyConflict, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Conflict }),
		bindScalar(KeyPathRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathRequired }),
		bindScalar(KeyIDRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IDRequired }),
		bindScalar(KeyPolicyDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PolicyDenied }),
		bindScalar(KeyUnknownTarget, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.UnknownTarget }),
		bindScalar(KeyMissing, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Missing }),
		bindScalar(KeyForbidden, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Forbidden }),
		bindScalar(KeySelectorEmpty, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorEmpty }),
		bindScalar(KeySelectorAmbiguous, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorAmbiguous }),
		bindScalar(KeyRejectObservation, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Rejection.RejectObservation }),
		bindScalar(KeyResponseToolsCallable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.ToolsCallable }),
		bindScalar(KeyResponseStructuredOutput, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.StructuredOutput }),
	}
}

func mcpDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: MCPSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: MCPSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(KeyMcpServerID, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPServerID }),
		bindScalar(KeyMcpToolName, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPToolName }),
		bindScalar(KeyMcpQualifiedTool, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPQualifiedTool }),
		bindScalar(KeyMcpServerConfigured, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerConfigured }),
		bindScalar(KeyMcpServerEnabled, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerEnabled }),
		bindScalar(KeyMcpConfiguredServers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.configuredServers() }),
		bindScalar(KeyMcpEnabledServers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.enabledServers() }),
		bindScalar(KeyMcpCallOk, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPCallOK }),
		bindScalar(KeyMcpErrorCode, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPErrorCode }),
		bindScalar(KeyMcpSchemaMatched, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPSchemaMatched }),
		bindScalar(KeyMcpResult, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.MCP.MCPFields) }),
	}
}

func hostCounterDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: CountersSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(KeyRepeatedRejectionCode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Counters.RepeatedRejectCode }),
		bindScalar(KeyRepeatCount, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.RepeatCount }),
		bindScalar(KeyFruitlessSearchRun, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.FruitlessSearchRun }),
		bindScalar(KeyCodeRejectResponses, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.CodeRejectResponses }),
		bindScalar(KeyDeferredUnactivated, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.DeferredUnactivated }),
	}
}

func credentialDomainBindings() []domainFactBinding {
	credApp := FactApplicability{Anchors: []string{AnchorCredentialAssignment}}
	srcEvent := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: CredentialSourceSymbol, Kind: SourcePureDerivation}
	srcLedger := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(KeyAssignment, srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.Assignment }),
		bindScalar(KeyListed, srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.Listed }),
		bindScalar(KeyCredentialLength, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLength }),
		bindScalar(KeyCredentialDistinctWords, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialDistinctWords }),
		bindScalar(KeyCredentialLongestRun, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLongestRun }),
		bindScalar(KeyCredentialRunClasses, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialRunClasses }),
		bindScalar(KeyCredentialFingerprint, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.CredentialFingerprint }),
		bindScalar(KeyCredentialHarvested, srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialHarvested }),
		bindScalar(KeyCredentialIgnored, srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialIgnored }),
	}
}

func engineIdentityDomainBindings() []domainFactBinding {
	srcCounter := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter}
	srcAnchor := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", Kind: SourceTypedEvent}
	srcReject := FactSource{Symbol: "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", Kind: SourceTypedEvent}
	srcGuard := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.GuardContext", Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(KeyFireCount, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.FireCount }),
		bindScalar(KeyBreakerCount, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.BreakerCount }),
		bindScalar(KeySameCodeRejectRun, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCodeRejectRun }),
		bindScalar(KeySameCallRun, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCallRun }),
		bindScalar(KeyCredentialDecisions, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.CredentialDecisions }),
		bindScalar(KeyAnchor, srcAnchor, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Anchor }),
		bindScalar(KeyRejectionCode, srcReject, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.ObservedRejectCode.String() }),
		bindScalar(KeyToolProfile, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.PermissionProfile }),
		bindScalar(KeySessionPosture, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.SessionPosture }),
		bindScalar(KeyPrincipal, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.Principal }),
		bindScalar(KeyPrincipalRoles, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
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
		ScalarBinding(KeyArgumentSchemaMatchesTool, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyCapabilityContractKnown, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyCapabilityRequestFields, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeySupportsSocketPaths, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeySupportsLocalListen, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeySupportsLoopbackConnect, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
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
		ScalarBinding(KeySocketPathReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(KeySocketURLReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(KeyOwnSocketPathReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(KeyOwnSocketURLReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
	}
}

func diagnosticKnowledgeRegistrations() []BindingRegistration {
	src := FactSource{Symbol: DiagnosticKnowledgeSourceSymbol, Kind: SourcePureDerivation}
	return []BindingRegistration{
		ScalarBinding(KeyRevisionChangeObserved, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyLimitObservationKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyGlobLimitKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyBackgroundLimitKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyAwaitedCapacityKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyFailureCountKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}
}

func nextStepsRegistration() BindingRegistration {
	return ScalarBinding(
		KeyNextSteps,
		FactSource{Symbol: NextStepsSourceSymbol, Kind: SourcePureDerivation},
		allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
	)
}

func packWordsRegistrations() []BindingRegistration {
	src := FactSource{Symbol: PackWordsSourceSymbol, Kind: SourcePureDerivation}
	return []BindingRegistration{
		ScalarBinding(KeyVerdictKeptOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyDatabaseResume, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyReasonCause, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(KeyReasonFix, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}
}

func recoveryReg[T any](key FactKey[T]) BindingRegistration {
	src := FactSource{Symbol: RecoveryToolsSourceSymbol, Kind: SourceCatalogProperty}
	return ScalarBinding(key, src, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative)
}

func recoveryToolsDomainRegistrations() []BindingRegistration {
	out := []BindingRegistration{
		recoveryReg(KeyOfferedTools),
		recoveryReg(KeyCommandOperationReachable),
		recoveryReg(KeyCommandExternalReachable),
		recoveryReg(KeyAdmittedProcessCapabilityFields),
		recoveryReg(KeyCommandLoadableWithoutSchema),
		recoveryReg(KeyAdmittedCommandForms),
		recoveryReg(KeySurfaceSnapshotHandles),
		recoveryReg(KeyCommandLoaderCall),
		recoveryReg(KeyAdmittedStreamEditForms),
		recoveryReg(KeyStreamEditFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedArchiveForms),
		recoveryReg(KeyArchiveUnzipStreamCall),
		recoveryReg(KeyArchiveTarListCall),
		recoveryReg(KeyArchiveTarExtractCall),
		recoveryReg(KeyArchiveFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedMutationForms),
		recoveryReg(KeyMutationFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedSecretConfigForms),
		recoveryReg(KeySecretYqEditCall),
		recoveryReg(KeySecretExternalCommandAdmitted),
		recoveryReg(KeySecretVariableAdmitted),
		recoveryReg(KeySecretFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedFileReadForms),
		recoveryReg(KeyFileReadFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedRawReadForms),
		recoveryReg(KeyRawReadFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedLargeReadForms),
		recoveryReg(KeyLargeReadFormsLoadableWithoutSchema),
		recoveryReg(KeyAdmittedReadAddressingForms),
		recoveryReg(KeyReadSymbolCall),
		recoveryReg(KeyReadRangeCall),
		recoveryReg(KeyReadWindowCalls),
		recoveryReg(KeyReadAddressingFormsLoadableWithoutSchema),
		recoveryReg(KeyCommandYqEditReachable),
		recoveryReg(KeyCommandTextFileReachable),
		recoveryReg(KeyCommandGitConfigReachable),
		recoveryReg(KeyCommandSedReachable),
		recoveryReg(KeyCommandGrepReachable),
	}
	for _, fact := range CanCallFacts() {
		out = append(out, recoveryReg(generatedCanCallFactKeys[fact]))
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
