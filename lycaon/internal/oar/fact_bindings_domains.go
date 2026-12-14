package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Compiled producer symbols bound to each OAR fact domain.
const (
	InvocationSourceSymbol           = "github.com/lycaon/lycaon/internal/oar.InvocationFacts"
	ToolPropertySourceSymbol         = toolcontract.ToolPropertySourceSymbol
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
	NextStepsSourceSymbol            = "github.com/lycaon/lycaon/internal/oar.ResolveNextSteps"
)

// DomainBindingProvider supplies typed OAR bindings for one domain during host assembly.
type DomainBindingProvider func(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error)

// domainFactBinding pairs ONE typed BindingRegistration (whose FactType comes from the
// Go producer type T via NewFactKey[T], never copied from env.Facts) with ONE typed
// publish closure writing through PublishFact[T].
type domainFactBinding struct {
	profile      string
	hostOnly     bool
	registration BindingRegistration
	publish      func(sp *SourcePublisher, gc *GuardContext) error
}

func isPaintedWolfHost(decl *EngineDeclaration) bool {
	return decl != nil && strings.TrimSpace(decl.Host) == oarcopy.HostFactNamespace
}

func (b domainFactBinding) appliesToEnv(env *oarcore.Environment, paintedWolfHost bool) bool {
	if env == nil {
		return false
	}
	if b.profile != "" {
		return env.Profiles[b.profile]
	}
	if b.hostOnly {
		if !paintedWolfHost {
			return false
		}
		_, declared := env.Facts[b.registration.Name]
		return declared
	}
	return true
}

func bindScalar[T any](
	key FactKey[T],
	source FactSource,
	app FactApplicability,
	capture CapturePoint,
	absence AbsenceSemantics,
	authority FactAuthority,
	read func(*GuardContext) T,
) domainFactBinding {
	return domainFactBinding{
		profile:      key.Profile,
		hostOnly:     strings.HasPrefix(key.Name, oarcopy.HostFactNamespace+"."),
		registration: ScalarBinding(key, source, app, capture, absence, authority),
		publish: func(sp *SourcePublisher, gc *GuardContext) error {
			return PublishFact(sp, key, read(gc))
		},
	}
}

func bindOptionalScalar[T any](
	key FactKey[T],
	source FactSource,
	app FactApplicability,
	capture CapturePoint,
	authority FactAuthority,
	read func(*GuardContext) (T, bool),
) domainFactBinding {
	return domainFactBinding{
		profile:      key.Profile,
		hostOnly:     strings.HasPrefix(key.Name, oarcopy.HostFactNamespace+"."),
		registration: ScalarBinding(key, source, app, capture, AbsenceExplicitZeroDistinct, authority),
		publish: func(sp *SourcePublisher, gc *GuardContext) error {
			val, present := read(gc)
			if !present {
				return nil
			}
			return PublishFact(sp, key, val)
		},
	}
}

var allAnchorsApp = FactApplicability{AllApplicableAnchors: true}

func invocationDomainBindings() []domainFactBinding {
	srcEvent := FactSource{Symbol: InvocationSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: InvocationSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(FactTool, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.Tool }),
		bindScalar(FactToolArgs, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.Invocation.ToolArgs) }),
		bindScalar(FactPatternParseOk, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.PatternParseOK }),
		bindScalar(FactArgValidationErrors, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Invocation.ArgValidationErrors) }),
		bindScalar(FactArgValidationReason, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationReason }),
		bindScalar(FactArgValidationField, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationField }),
		bindScalar(FactCommandNotArgv, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.CommandNotArgv }),
		bindScalar(FactHTTPRequestWebPage, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestWebPage }),
		bindScalar(FactHTTPRequestLoopbackOtherSession, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestLoopbackOtherSession }),
		bindScalar(FactReceivingToolSummarize, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.Tool == "summarize" }),
		bindScalar(FactNativeOperation, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.NativeOperation }),
		bindScalar(FactOperation, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string {
				if gc.Invocation.NativeOperation != "" {
					return gc.Invocation.NativeOperation
				}
				return gc.Invocation.Tool
			}),
		bindOptionalScalar(FactCommandForm, srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (string, bool) {
				form := oarcopy.CommandFormOf(gc.Invocation.NativeOperation)
				return form, form != ""
			}),
	}
}

var (
	toolPropertyByKey, toolPropertyByFact = buildToolPropertyIndexes()
)

func buildToolPropertyIndexes() (map[string]toolcontract.ToolPropertyBinding, map[string]toolcontract.ToolPropertyBinding) {
	bindings := toolcontract.ToolPropertyBindings()
	byKey := make(map[string]toolcontract.ToolPropertyBinding, len(bindings))
	byFact := make(map[string]toolcontract.ToolPropertyBinding, len(bindings))
	for _, b := range bindings {
		byKey[b.Property] = b
		byFact[b.FactName] = b
	}
	return byKey, byFact
}

func bindToolProperty(binding toolcontract.ToolPropertyBinding) domainFactBinding {
	src := FactSource{Symbol: binding.SourceSymbol, Kind: SourceCatalogProperty, Description: binding.Description}
	return bindScalar(NewFactKey[bool](binding.FactName, oarcore.TypeBool), src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
		func(gc *GuardContext) bool {
			return binding.Read(toolcontract.InvocationClassesOf(gc.Invocation.Tool))
		})
}

// toolPropertyBindingForDecl validates that a declared host fact's tool_property
// metadata matches its compiled toolcontract.ToolPropertyBinding descriptor
// (both Property and FactName) and boolean type.
func toolPropertyBindingForDecl(f HostFactDecl, env *oarcore.Environment) (domainFactBinding, bool, error) {
	prop := strings.TrimSpace(f.ToolProperty)
	knownByFact, isKnownFact := toolPropertyByFact[f.Name]
	if prop == "" {
		if isKnownFact {
			return domainFactBinding{}, false, fmt.Errorf("oar host bindings: host fact %s is missing required tool_property %q", f.Name, knownByFact.Property)
		}
		return domainFactBinding{}, false, nil
	}
	binding, ok := toolPropertyByKey[prop]
	if !ok {
		return domainFactBinding{}, false, fmt.Errorf("oar host bindings: host fact %s declares unknown tool_property %q", f.Name, prop)
	}
	if binding.FactName != f.Name {
		return domainFactBinding{}, false, fmt.Errorf("oar host bindings: host fact %s declares tool_property %q, which belongs to %s", f.Name, prop, binding.FactName)
	}
	if factDecl, ok := env.Facts[f.Name]; !ok || factDecl.Type != oarcore.TypeBool {
		return domainFactBinding{}, false, fmt.Errorf("oar host bindings: tool_property fact %s has type %s, want %s", f.Name, factDecl.Type, oarcore.TypeBool)
	}
	return bindToolProperty(binding), true, nil
}

// toolPropertyRegistrations binds declared tool_property facts in decl against
// toolcontract.ToolPropertyBindings(), enforcing Property, FactName, and type.
func toolPropertyRegistrations(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error) {
	var out []BindingRegistration
	for _, f := range decl.HostFacts {
		b, ok, err := toolPropertyBindingForDecl(f, env)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, b.registration)
		}
	}
	return out, nil
}

// publishToolPropertyBindings publishes only the tool_property facts declared
// in decl through their catalog-property SourcePublisher.
func publishToolPropertyBindings(pub *FactPublisher, gc *GuardContext, decl *EngineDeclaration, sourcePubs map[string]*SourcePublisher) error {
	env := pub.set.Environment()
	for _, f := range decl.HostFacts {
		b, ok, err := toolPropertyBindingForDecl(f, env)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := publishOneDomainBinding(pub, gc, b, sourcePubs); err != nil {
			return err
		}
	}
	return nil
}

func sessionDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: SessionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(FactUnpublishedToolTextPending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.UnpublishedToolTextPending }),
		bindScalar(FactMidTurnCitationsRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationsRequired }),
		bindScalar(FactMidTurnCitationAttempted, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationAttempted }),
		bindScalar(FactMidTurnEvidenceUnreadable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnEvidenceUnreadable }),
		bindScalar(FactLastAssistant, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.LastAssistant }),
		bindScalar(FactTurnTools, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Session.TurnTools) }),
		bindScalar(FactSessionMode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.SessionMode }),
		bindScalar(FactSurface, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Surface }),
		bindScalar(FactSurfaceExecutionMode, FactSource{Symbol: SessionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return surfaceExecutionMode(gc.Session.Surface) }),
		bindScalar(FactScratchAvailable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.ScratchAvailable }),
		bindScalar(FactSurfaceMayFinish, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.SurfaceMayFinish }),
		bindScalar(FactIsHostCycleTurn, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.IsHostCycleTurn }),
		bindScalar(FactCloseoutSurface, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.CloseoutSurface }),
		bindScalar(FactPendingUserInput, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.PendingUserInput }),
		bindScalar(FactStubValid, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.StubValid }),
		bindOptionalScalar(FactWorkerLeg, src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Session.WorkerLeg }),
		bindScalar(FactPhase, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Phase }),
	}
}

func progressDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ProgressSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(FactProgressOpenItems, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Progress.ProgressOpenItems }),
		bindScalar(FactProgressHasOneOpenItem, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressOpenItems == 1 }),
		bindScalar(FactProgressHasOpenSteps, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressHasOpenSteps }),
		bindScalar(FactProgressReconcileNeeded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressReconcileNeeded }),
		bindScalar(FactProgressClosureArmed, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressClosureArmed }),
		bindScalar(FactProgressGatedTool, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressGatedTool }),
		bindScalar(FactProgressMissing, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressMissing }),
		bindScalar(FactCloseoutHasAnswer, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutHasAnswer }),
		bindScalar(FactCloseoutOnlyRepairDirectives, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutOnlyRepairDirectives }),
		bindScalar(FactTaskEnvelopeEcho, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.TaskEnvelopeEcho }),
		bindScalar(FactVerifyRequired, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyRequired }),
		bindScalar(FactVerifierPass, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifierPass }),
		bindScalar(FactVerifyHasCommand, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyHasCommand }),
		bindScalar(FactVerifyDeclared, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyDeclared }),
	}
}

func workflowDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: WorkflowSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(FactBatchPhase, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.BatchPhase }),
		bindScalar(FactBatchClosed, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.BatchClosed }),
		bindScalar(FactSynthesisWrapupToolForbidden, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.SynthesisWrapupToolForbidden }),
		bindScalar(FactReviewLoopActive, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewLoopActive }),
		bindScalar(FactBatchReadyIgnoringProgress, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.BatchReadyIgnoringProgress }),
		bindScalar(FactSynthesisDelayCount, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workflow.SynthesisDelayCount }),
		bindScalar(FactReviewVerdictGateOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewVerdictGateOpen }),
		bindScalar(FactVerdictDelayCount, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workflow.VerdictDelayCount }),
		bindScalar(FactCloseoutGatesOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.CloseoutGatesOpen }),
		bindScalar(FactCloseoutGateOpenLeaves, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.CloseoutGateOpenLeaves }),
		bindScalar(FactWorkflowReportPhasePending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.WorkflowReportPhasePending }),
		bindScalar(FactPhaseObligationPending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.PhaseObligationPending }),
		bindScalar(FactPhaseObligationKinds, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.PhaseObligationKinds }),
	}
}

func workersDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(FactAskWorkerWrites, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AskWorkerWrites }),
		bindScalar(FactWorkersIdle, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkersIdle }),
		bindScalar(FactWorkerSpawnBlocked, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerSpawnBlocked }),
		bindScalar(FactActiveWorkerCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWorkerCount }),
		bindScalar(FactPendingOverlayPromote, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PendingOverlayPromote }),
		bindScalar(FactPathIsWorkerBranch, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PathIsWorkerBranch }),
		bindScalar(FactWorkerAttemptedMutation, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerAttemptedMutation }),
		bindScalar(FactScopeMode, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.ScopeMode }),
		bindScalar(FactProfileMutationCapable, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.ProfileMutationCapable }),
		bindScalar(FactBaseOverlayID, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.BaseOverlayID }),
		bindScalar(FactBaseOverlayResolves, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayResolves }),
		bindScalar(FactBaseOverlayChecked, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayChecked }),
		bindScalar(FactBaseOverlayPending, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayPending }),
		bindScalar(FactActiveReadCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveReadCount }),
		bindScalar(FactActiveWriteCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWriteCount }),
		bindScalar(FactMaxWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWorkers }),
		bindScalar(FactMaxReadWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxReadWorkers }),
		bindScalar(FactMaxWriteWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWriteWorkers }),
		bindScalar(FactAgentIsScout, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsScout }),
		bindScalar(FactAgentIsImplementer, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsImplementer }),
	}
}

func groundingDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(FactUnobservedCitedPaths, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedPaths) }),
		bindScalar(FactUnobservedCitedUrls, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedURLs) }),
		bindScalar(FactUnobservedCitedHandles, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedHandles) }),
		bindScalar(FactClaimsCompletion, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ClaimsCompletion }),
		bindScalar(FactHasMatchingLedgerJob, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.HasMatchingLedgerJob }),
		bindScalar(FactWorkerSummaryPresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerSummaryPresent }),
		bindScalar(FactWorkerArtifactPresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactPresent }),
		bindScalar(FactWorkerArtifactMeasured, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactMeasured }),
		bindScalar(FactCitationUnverifiable, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.CitationUnverifiable }),
		bindScalar(FactScoutSurveyEvidencePresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ScoutSurveyEvidencePresent }),
		bindScalar(FactSurfaceClaimUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.SurfaceClaimUngrounded }),
		bindScalar(FactPageMeasureUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.PageMeasureUngrounded }),
		bindScalar(FactProfileSurveysProjectTree, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ProfileSurveysProjectTree }),
		bindScalar(FactRepoKnownEmpty, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.RepoKnownEmpty }),
		bindScalar(FactLastAuditUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.LastAuditUngrounded }),
		bindScalar(FactGroundingEscalated, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.GroundingEscalated }),
	}
}

func executionDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: ExecutionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar(FactConfineApplied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ConfineApplied }),
		bindScalar(FactNetworkMode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.NetworkMode }),
		bindScalar(FactDenialSubject, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.DenialSubject }),
		bindScalar(FactConfineSignals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.ConfineSignals) }),
		bindScalar(FactFailedStages, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.FailedStages) }),
		bindScalar(FactProcessRunning, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ProcessRunning }),
		bindScalar(FactSettledProcesses, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.SettledProcesses }),
		bindScalar(FactGitTransportCause, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCause }),
		bindScalar(FactGitTransportOutsideSandbox, FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.GitTransportCause(gc.Execution.GitTransportCause).OutsideSandbox()
			}),
		bindScalar(FactGitTransportStage, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportStage }),
		bindScalar(FactGitTransportDestination, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportDestination }),
		bindScalar(FactGitTransportPort, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPort }),
		bindScalar(FactGitTransportLoopbackRetryable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GitTransportLoopbackRetryable }),
		bindScalar(FactGitTransportPolicyReason, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPolicyReason }),
		bindScalar(FactGitTransportErrorClass, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportErrorClass }),
		bindScalar(FactGitTransportCommand, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCommand }),
		bindScalar(FactGitTransportExitCode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.GitTransportExitCode }),
		bindScalar(FactCompletedStages, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.CompletedStages) }),
		bindScalar(FactGhCredentialStoreRefused, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GHCredentialStoreRefused }),
		bindScalar(FactSshFailureCause, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHFailureCause }),
		bindScalar(FactSshFailureOutsideSandbox, FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.SSHFailureCause(gc.Execution.SSHFailureCause).OutsideSandbox()
			}),
		bindScalar(FactSshStage, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHStage }),
		bindScalar(FactSshDestination, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHDestination }),
		bindScalar(FactSshTrustPath, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHTrustPath }),
		bindScalar(FactSshAgentSocket, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHAgentSocket }),
		bindScalar(FactSshProbedPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.SSHProbedPaths) }),
		bindScalar(FactSshClientIsNativeGit, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SSHClientIsNativeGit }),
	}
}

// surfaceExecutionMode is the execution-mode family a coordinator surface
// declares. The surface fact also carries anchor-plane surfaces such as the
// worker surface, which are not coordinator surfaces and have no family.
// OAR reads an absent declared fact as its typed zero, so leaving the fact
// unwritten would read the same "": membership is checked explicitly instead.
func surfaceExecutionMode(surface string) string {
	if !surfacecatalog.Declares(surface) {
		return ""
	}
	return surfacecatalog.ExecutionMode(surface)
}
