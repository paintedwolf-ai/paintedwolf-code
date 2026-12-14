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
		bindScalar(FactOrdinaryWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWritePaths) }),
		bindScalar(FactOrdinaryWriteGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OrdinaryWriteGrants) }),
		bindScalar(FactRefusedWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWritePaths) }),
		bindScalar(FactRefusedWriteGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedWriteGrants) }),
		bindScalar(FactRefusedReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadPaths) }),
		bindScalar(FactOptionalReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.OptionalReadPaths) }),
		bindScalar(FactRefusedReadGrants, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedReadGrants) }),
		bindScalar(FactRefusedMultipleReadGrants, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return len(gc.Refusals.RefusedReadGrants) > 1 }),
		bindScalar(FactRefusedCredentialStorePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedCredentialStorePaths) }),
		bindScalar(FactRefusedTerminalReadPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalReadPaths) }),
		bindScalar(FactRefusedTerminalWritePaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedTerminalWritePaths) }),
		bindScalar(FactRefusedSocketPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketPaths) }),
		bindScalar(FactOwnSocketReferenceAvailable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Refusals.OwnSocketReferenceAvailable }),
		bindScalar(FactRefusedOwnSocketPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedOwnSocketPaths) }),
		bindScalar(FactRefusedSocketHostResources, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSocketHostResources) }),
		bindScalar(FactRefusedConnectPorts, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedConnectPorts) }),
		bindScalar(FactRefusedListenPorts, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedListenPorts) }),
		bindScalar(FactRefusedSignals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.RefusedSignals) }),
		bindScalar(FactUnsandboxedRefusals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Refusals.UnsandboxedRefusals) }),
		bindScalar(FactRefusedCapabilityFamilies, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Refusals.capabilityFamilyCount() }),
	}
}

func sourceDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: SourceDomainSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(FactWorktreeStalePaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeStalePaths) }),
		bindScalar(FactWorktreeLeftoverPaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeLeftoverPaths) }),
		bindScalar(FactWorktreeConflictPaths, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Source.WorktreeConflictPaths) }),
		bindScalar(FactEditorconfigMismatch, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.EditorConfigMismatch }),
		bindScalar(FactGitNoRepositoryOnWriteLeg, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.GitNoRepositoryOnWriteLeg }),
		bindScalar(FactSourceAnalysisUnavailable, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SourceAnalysisUnavailable }),
		bindScalar(FactSyntaxCheckOverridden, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Source.SyntaxCheckOverridden }),
		bindScalar(FactReproducedSourceLines, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceLines }),
		bindScalar(FactReproducedSourceFileLines, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceFileLines }),
		bindScalar(FactReproducedSourcePath, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Source.ReproducedSourcePath }),
		bindScalar(FactReproducedSourceStartLine, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceStartLine }),
		bindScalar(FactReproducedSourceEndLine, srcDeriv, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Source.ReproducedSourceEndLine }),
	}
}

func accessDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: AccessSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: AccessSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(FactPathOutsideScope, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return EvalPathOutsideScope(gc, gc.Invocation.Tool) }),
		bindScalar(FactActionHostResourceDenials, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Access.ActionHostResourceDenials) }),
	}
}

func contentAndDetectorDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: ContentSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ContentSourceSymbol, Kind: SourcePureDerivation}
	srcDet := FactSource{Symbol: DetectorSourceSymbol, Kind: SourceDetector}
	return []domainFactBinding{
		// Explicit presence distinguishes empty observed content (0) from unset content.
		bindOptionalScalar(FactContentLength, srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (int64, bool) {
				if gc.Content.ContentSet || gc.Content.ContentLength > 0 {
					return gc.Content.ContentLength, true
				}
				return 0, false
			}),
		bindScalar(FactContentRoles, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentRoles) }),
		bindScalar(FactContentOrigins, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentOrigins) }),
		bindScalar(FactContentAuthorities, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentAuthorities) }),
		bindScalar(FactContentTrustTiers, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentTrustTiers) }),
		bindScalar(FactContentSources, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Content.ContentSources) }),
		bindScalar(FactContentSegmentCount, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Content.ContentSegmentCount }),
		bindScalar(FactContentContainsUntrusted, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Content.ContentContainsUntrusted }),
		bindScalar(FactJsonUnescapedNewline, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnescapedNewline
			}),
		bindScalar(FactJsonUnexpectedEnd, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticUnexpectedEnd
			}),
		bindScalar(FactJsonInvalidEscape, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return gc.Content.ToolCallDiagnostic == failure.ToolCallJSONDiagnosticInvalidEscape
			}),
		bindScalar(FactPromptInjectionScore, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.PromptInjectionScore }),
		bindScalar(FactJailbreakScore, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) float64 { return gc.Content.JailbreakScore }),
		bindScalar(FactPiiEntities, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.PIIEntities) }),
		bindScalar(FactSecretMatches, srcDet, allAnchorsApp, CaptureDetector, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []map[string]any { return mapList(gc.Content.SecretMatches) }),
	}
}

func rejectionAndResponseDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: RejectionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(FactIsDirectory, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IsDirectory }),
		bindScalar(FactNotFound, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotFound }),
		bindScalar(FactPathDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathDenied }),
		bindScalar(FactBulkDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BulkDenied }),
		bindScalar(FactBinaryDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BinaryDenied }),
		// Explicit presence: when authoritative ModeDenied is false/unset, diagnostic
		// session_mode == "agent" may still supply it; when true, authoritative wins.
		bindOptionalScalar(FactModeDenied, src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Rejection.ModeDenied }),
		bindScalar(FactPathEscape, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathEscape }),
		bindScalar(FactBeyondEof, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.BeyondEOF }),
		bindScalar(FactNotRunning, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.NotRunning }),
		bindScalar(FactUnsupported, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Unsupported }),
		bindScalar(FactResourceLimit, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.ResourceLimit }),
		bindScalar(FactConflict, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Conflict }),
		bindScalar(FactPathRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PathRequired }),
		bindScalar(FactIDRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.IDRequired }),
		bindScalar(FactPolicyDenied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.PolicyDenied }),
		bindScalar(FactUnknownTarget, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.UnknownTarget }),
		bindScalar(FactMissing, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Missing }),
		bindScalar(FactForbidden, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.Forbidden }),
		bindScalar(FactSelectorEmpty, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorEmpty }),
		bindScalar(FactSelectorAmbiguous, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Rejection.SelectorAmbiguous }),
		bindScalar(FactRejectObservation, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Rejection.RejectObservation }),
		bindScalar(FactResponseToolsCallable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.ToolsCallable }),
		bindScalar(FactResponseStructuredOutput, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Response.StructuredOutput }),
	}
}

func mcpDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: MCPSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: MCPSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(FactMcpServerID, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPServerID }),
		bindScalar(FactMcpToolName, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPToolName }),
		bindScalar(FactMcpQualifiedTool, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPQualifiedTool }),
		bindScalar(FactMcpServerConfigured, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerConfigured }),
		bindScalar(FactMcpServerEnabled, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPServerEnabled }),
		bindScalar(FactMcpConfiguredServers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.configuredServers() }),
		bindScalar(FactMcpEnabledServers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return gc.MCP.enabledServers() }),
		bindScalar(FactMcpCallOk, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPCallOK }),
		bindScalar(FactMcpErrorCode, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.MCP.MCPErrorCode }),
		bindScalar(FactMcpSchemaMatched, srcEvent, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.MCP.MCPSchemaMatched }),
		bindScalar(FactMcpResult, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.MCP.MCPFields) }),
	}
}

func hostCounterDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: CountersSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(FactRepeatedRejectionCode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Counters.RepeatedRejectCode }),
		bindScalar(FactRepeatCount, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.RepeatCount }),
		bindScalar(FactFruitlessSearchRun, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.FruitlessSearchRun }),
		bindScalar(FactCodeRejectResponses, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.CodeRejectResponses }),
		bindScalar(FactDeferredUnactivated, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Counters.DeferredUnactivated }),
	}
}

func credentialDomainBindings() []domainFactBinding {
	credApp := FactApplicability{Anchors: []string{AnchorCredentialAssignment}}
	srcEvent := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: CredentialSourceSymbol, Kind: SourcePureDerivation}
	srcLedger := FactSource{Symbol: CredentialSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(FactAssignment, srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.Assignment }),
		bindScalar(FactListed, srcEvent, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.Listed }),
		bindScalar(FactCredentialLength, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLength }),
		bindScalar(FactCredentialDistinctWords, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialDistinctWords }),
		bindScalar(FactCredentialLongestRun, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialLongestRun }),
		bindScalar(FactCredentialRunClasses, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Credential.CredentialRunClasses }),
		bindScalar(FactCredentialFingerprint, srcDeriv, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Credential.CredentialFingerprint }),
		bindScalar(FactCredentialHarvested, srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialHarvested }),
		bindScalar(FactCredentialIgnored, srcLedger, credApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Credential.CredentialIgnored }),
	}
}

func engineIdentityDomainBindings() []domainFactBinding {
	srcCounter := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.CounterStore", Kind: SourceEngineCounter}
	srcAnchor := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.publishOccurrenceAnchor", Kind: SourceTypedEvent}
	srcReject := FactSource{Symbol: "github.com/lycaon/lycaon/internal/toolfeedback.ApplyToolRejectObservations", Kind: SourceTypedEvent}
	srcGuard := FactSource{Symbol: "github.com/lycaon/lycaon/internal/oar.GuardContext", Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(FactFireCount, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.FireCount }),
		bindScalar(FactBreakerCount, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.BreakerCount }),
		bindScalar(FactSameCodeRejectRun, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCodeRejectRun }),
		bindScalar(FactSameCallRun, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.SameCallRun }),
		bindScalar(FactCredentialDecisions, srcCounter, allAnchorsApp, CaptureEngineCounter, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) int64 { return gc.Counters.CredentialDecisions }),
		bindScalar(FactAnchor, srcAnchor, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Anchor }),
		bindScalar(FactRejectionCode, srcReject, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.ObservedRejectCode.String() }),
		bindScalar(FactSessionRole, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.Role }),
		bindScalar(FactToolProfile, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.PermissionProfile }),
		bindScalar(FactSessionPosture, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.SessionPosture }),
		bindScalar(FactPrincipal, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
			func(gc *GuardContext) string { return gc.Session.Principal }),
		bindScalar(FactPrincipalRoles, srcGuard, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityEngine,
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
		ScalarBinding(FactCommandSurface, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactSyntaxOverrideCommands, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactArgumentSchemaMatchesTool, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactCapabilityContractKnown, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactCapabilityRequestFields, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactSupportsSocketPaths, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactSupportsLocalListen, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactSupportsLoopbackConnect, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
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
		ScalarBinding(FactSocketPathReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(FactSocketURLReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(FactOwnSocketPathReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
		ScalarBinding(FactOwnSocketURLReferences, src, allAnchorsApp, CaptureOccurrence, AbsenceExplicitZeroDistinct, AuthorityAuthoritative),
	}
}

func diagnosticKnowledgeRegistrations() []BindingRegistration {
	src := FactSource{Symbol: DiagnosticKnowledgeSourceSymbol, Kind: SourcePureDerivation}
	return []BindingRegistration{
		ScalarBinding(FactRevisionChangeObserved, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactLimitObservationKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactGlobLimitKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactBackgroundLimitKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactAwaitedCapacityKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
		ScalarBinding(FactFailureCountKnown, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative),
	}
}

func nextStepsRegistration() BindingRegistration {
	return ScalarBinding(
		FactNextSteps,
		FactSource{Symbol: NextStepsSourceSymbol, Kind: SourcePureDerivation},
		allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
	)
}

func recoveryReg[T any](key FactKey[T]) BindingRegistration {
	src := FactSource{Symbol: RecoveryToolsSourceSymbol, Kind: SourceCatalogProperty}
	return ScalarBinding(key, src, allAnchorsApp, CaptureLazy, AbsenceZeroDefault, AuthorityAuthoritative)
}

func recoveryToolsDomainRegistrations() []BindingRegistration {
	out := []BindingRegistration{
		recoveryReg(FactOfferedTools),
		recoveryReg(FactCommandOperationReachable),
		recoveryReg(FactCommandExternalReachable),
		recoveryReg(FactAdmittedProcessCapabilityFields),
		recoveryReg(FactCommandLoadableWithoutSchema),
		recoveryReg(FactAdmittedCommandForms),
		recoveryReg(FactAskUserSecretAllowed),
		recoveryReg(FactAskUserLoadableWithoutSchema),
		recoveryReg(FactTaskCallable),
		recoveryReg(FactSurfaceSnapshotHandles),
		recoveryReg(FactCommandLoaderCall),
		recoveryReg(FactUncompressedReaderCall),
		recoveryReg(FactAdmittedStreamEditForms),
		recoveryReg(FactStreamEditFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedArchiveForms),
		recoveryReg(FactArchiveUnzipStreamCall),
		recoveryReg(FactArchiveTarListCall),
		recoveryReg(FactArchiveTarExtractCall),
		recoveryReg(FactArchiveFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedMutationForms),
		recoveryReg(FactMutationFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedSecretConfigForms),
		recoveryReg(FactSecretJqEditCall),
		recoveryReg(FactSecretExternalCommandAdmitted),
		recoveryReg(FactSecretVariableAdmitted),
		recoveryReg(FactSecretFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedSourceReadForms),
		recoveryReg(FactSourceReadFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedRangeReadForms),
		recoveryReg(FactRangeReadFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedTextSearchForms),
		recoveryReg(FactTextSearchFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedFileReadForms),
		recoveryReg(FactFileReadFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedRawReadForms),
		recoveryReg(FactRawReadFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedLargeReadForms),
		recoveryReg(FactLargeReadFormsLoadableWithoutSchema),
		recoveryReg(FactAdmittedReadAddressingForms),
		recoveryReg(FactReadSymbolCall),
		recoveryReg(FactReadRangeCall),
		recoveryReg(FactReadWindowCalls),
		recoveryReg(FactReadAddressingFormsLoadableWithoutSchema),
		recoveryReg(FactCommandJqEditReachable),
		recoveryReg(FactCommandGitConfigReachable),
		recoveryReg(FactCommandWcReachable),
		recoveryReg(FactCommandTeeReachable),
		recoveryReg(FactCommandSedReachable),
		recoveryReg(FactCommandFindReachable),
		recoveryReg(FactCommandGrepReachable),
		recoveryReg(FactCommandRepoMapReachable),
	}
	for _, fact := range CanCallFacts() {
		key, ok := generatedCanCallFactKeys[fact]
		if !ok {
			panic(fmt.Sprintf("oar: missing generated FactKey for can-call fact %q", fact))
		}
		out = append(out, recoveryReg(key))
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
