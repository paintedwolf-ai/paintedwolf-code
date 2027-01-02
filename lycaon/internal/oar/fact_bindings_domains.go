package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hostfact"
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
	DiagnosticProjectionSourceSymbol = "github.com/lycaon/lycaon/internal/oarcopy.DiagnosticFactsFromData"
	NextStepsSourceSymbol            = "github.com/lycaon/lycaon/internal/oar.ResolveNextSteps"
	PackWordsSourceSymbol            = "github.com/lycaon/lycaon/internal/oarcopy.BindWords"
)

// DomainBindingProvider supplies typed OAR bindings for one domain during host assembly.
type DomainBindingProvider func(decl *EngineDeclaration, env *oarcore.Environment) ([]BindingRegistration, error)

// domainFactBinding pairs ONE typed BindingRegistration (whose KeyType comes from the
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
	absence hostfact.AbsenceSemantics,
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
		bindScalar(KeyTool, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.Tool }),
		bindScalar(KeyToolArgs, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.Invocation.ToolArgs) }),
		bindScalar(KeyPatternParseOk, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.PatternParseOK }),
		bindScalar(KeyArgValidationErrors, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Invocation.ArgValidationErrors) }),
		bindScalar(KeyArgValidationReason, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationReason }),
		bindScalar(KeyArgValidationField, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationField }),
		bindScalar(KeyCommandNotArgv, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.CommandNotArgv }),
		bindScalar(KeyHTTPRequestWebPage, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestWebPage }),
		bindScalar(KeyHTTPRequestLoopbackOtherSession, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestLoopbackOtherSession }),
		bindScalar(KeyGitChangeUnrecorded, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.GitChangeUnrecorded }),
		bindScalar(KeyPythonOutsideAttempts, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Invocation.PythonOutsideAttempts }),
		bindScalar(KeyPythonOutsideLooks, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Invocation.PythonOutsideLooks }),
		bindScalar(KeyPythonOutsideReadRoute, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string {
				if !gc.Invocation.PythonOutsideReadRoute.Valid() {
					return ""
				}
				return string(gc.Invocation.PythonOutsideReadRoute)
			}),
		bindOptionalScalar(KeyPythonOutsideRouteCommand, srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) {
				if !gc.Invocation.PythonOutsideReadRoute.Valid() {
					return false, false
				}
				return gc.Invocation.PythonOutsideReadRoute == PythonOutsideReadRouteCommand, true
			}),
		bindScalar(KeyNativeOperation, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.NativeOperation }),
		bindScalar(KeyOperation, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string {
				if gc.Invocation.NativeOperation != "" {
					return gc.Invocation.NativeOperation
				}
				return gc.Invocation.Tool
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
			return binding.Read(gc.Invocation.ResolvedClasses())
		})
}

// toolPropertyBindingForDecl validates that a declared host fact's tool_property
// metadata matches its compiled toolcontract.ToolPropertyBinding descriptor
// (both Property and KeyName) and boolean type.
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
// toolcontract.ToolPropertyBindings(), enforcing Property, KeyName, and type.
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
		bindScalar(KeyUnpublishedToolTextPending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.UnpublishedToolTextPending }),
		bindScalar(KeyParksOnHostCondition, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.ParksOnHostCondition }),
		bindScalar(KeyWaitReached, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.WaitReached }),
		bindScalar(KeyMidTurnCitationsRequired, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationsRequired }),
		bindScalar(KeyMidTurnCitationAttempted, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationAttempted }),
		bindScalar(KeyMidTurnUncitedTold, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnUncitedTold }),
		bindScalar(KeyMidTurnDispatchObserved, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnDispatchObserved }),
		bindScalar(KeyMidTurnRepairMoot, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnRepairMoot }),
		bindScalar(KeyMidTurnEvidenceUnreadable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnEvidenceUnreadable }),
		bindScalar(KeyLastAssistant, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.LastAssistant }),
		bindScalar(KeySessionMode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.SessionMode }),
		bindScalar(KeySurface, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Surface }),
		bindScalar(KeySurfaceExecutionMode, FactSource{Symbol: SessionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return surfaceExecutionMode(gc.Session.Surface) }),
		bindScalar(KeyScratchAvailable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.ScratchAvailable }),
		bindScalar(KeySurfaceMayFinish, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.SurfaceMayFinish }),
		bindScalar(KeyIsHostCycleTurn, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.IsHostCycleTurn }),
		bindScalar(KeyCloseoutSurface, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.CloseoutSurface }),
		bindScalar(KeyPendingUserInput, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.PendingUserInput }),
		bindScalar(KeyStubValid, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.StubValid }),
		bindOptionalScalar(KeyWorkerLeg, src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Session.WorkerLeg }),
		bindScalar(KeyPhase, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Phase }),
	}
}

func progressDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ProgressSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(KeyProgressOpenItems, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Progress.ProgressOpenItems }),
		bindScalar(KeyProgressHasOneOpenItem, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressOpenItems == 1 }),
		bindScalar(KeyProgressHasOpenSteps, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressHasOpenSteps }),
		bindScalar(KeyProgressClosureArmed, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressClosureArmed }),
		bindScalar(KeyProgressGatedTool, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressGatedTool }),
		bindScalar(KeyProgressMissing, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressMissing }),
		bindScalar(KeyCloseoutHasAnswer, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutHasAnswer }),
		bindScalar(KeyCloseoutOnlyRepairDirectives, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutOnlyRepairDirectives }),
		bindScalar(KeyTaskEnvelopeEcho, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.TaskEnvelopeEcho }),
		bindScalar(KeyVerifyRequired, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyRequired }),
		bindScalar(KeyVerifierPass, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifierPass }),
	}
}

func workflowDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: WorkflowSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar(KeyBatchPhase, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.BatchPhase }),
		bindScalar(KeyBatchClosed, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.BatchClosed }),
		bindScalar(KeySynthesisWrapupToolForbidden, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.SynthesisWrapupToolForbidden }),
		bindScalar(KeyReviewLoopActive, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewLoopActive }),
		bindScalar(KeyReviewVerdictGateOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewVerdictGateOpen }),
		bindScalar(KeyVerdictDelayCount, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workflow.VerdictDelayCount }),
		bindScalar(KeyCloseoutGatesOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.CloseoutGatesOpen }),
		bindScalar(KeyCloseoutGateOpenLeaves, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.CloseoutGateOpenLeaves }),
		bindScalar(KeyWorkflowReportPhasePending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.WorkflowReportPhasePending }),
		bindScalar(KeyPhaseObligationPending, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.PhaseObligationPending }),
		bindScalar(KeyPhaseObligationKinds, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.PhaseObligationKinds }),
	}
}

func workersDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(KeyAskWorkerWrites, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AskWorkerWrites }),
		bindScalar(KeyWorkersIdle, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkersIdle }),
		bindScalar(KeyWorkerSpawnBlocked, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerSpawnBlocked }),
		bindScalar(KeyActiveWorkerCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWorkerCount }),
		bindScalar(KeyPendingOverlayPromote, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PendingOverlayPromote }),
		bindScalar(KeyPathIsWorkerBranch, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PathIsWorkerBranch }),
		bindScalar(KeyWorkerAttemptedMutation, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerAttemptedMutation }),
		bindScalar(KeyScopeMode, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.ScopeMode }),
		bindScalar(KeyProfileMutationCapable, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.ProfileMutationCapable }),
		bindScalar(KeyRosterHasFileReader, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.RosterHasFileReader }),
		bindScalar(KeyBaseOverlayID, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.BaseOverlayID }),
		bindScalar(KeyBaseOverlayResolves, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayResolves }),
		bindScalar(KeyBaseOverlayChecked, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayChecked }),
		bindScalar(KeyBaseOverlayPending, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayPending }),
		bindScalar(KeyActiveReadCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveReadCount }),
		bindScalar(KeyActiveWriteCount, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWriteCount }),
		bindScalar(KeyMaxWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWorkers }),
		bindScalar(KeyMaxReadWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxReadWorkers }),
		bindScalar(KeyMaxWriteWorkers, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWriteWorkers }),
		bindScalar(KeyAgentIsScout, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsScout }),
		bindScalar(KeyAgentIsImplementer, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsImplementer }),
	}
}

func groundingDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar(KeyUnobservedCitedPaths, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedPaths) }),
		bindScalar(KeyUnobservedCitedUrls, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedURLs) }),
		bindScalar(KeyUnobservedCitedHandles, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedHandles) }),
		bindScalar(KeyClaimsCompletion, srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ClaimsCompletion }),
		bindScalar(KeyHasMatchingLedgerJob, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.HasMatchingLedgerJob }),
		bindScalar(KeyWorkerSummaryPresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerSummaryPresent }),
		bindScalar(KeyWorkerArtifactPresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactPresent }),
		bindScalar(KeyWorkerArtifactMeasured, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactMeasured }),
		bindScalar(KeyCitationUnverifiable, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.CitationUnverifiable }),
		bindScalar(KeyScoutSurveyEvidencePresent, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ScoutSurveyEvidencePresent }),
		bindScalar(KeySurfaceClaimUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.SurfaceClaimUngrounded }),
		bindScalar(KeyPageMeasureUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.PageMeasureUngrounded }),
		bindScalar(KeyProfileSurveysProjectTree, srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ProfileSurveysProjectTree }),
		bindScalar(KeyRepoKnownEmpty, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.RepoKnownEmpty }),
		bindScalar(KeyLastAuditUngrounded, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.LastAuditUngrounded }),
		bindScalar(KeyGroundingEscalated, srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.GroundingEscalated }),
	}
}

func executionDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: ExecutionSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar(KeyConfineApplied, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ConfineApplied }),
		bindScalar(KeyCheckUnverifiable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.CheckUnverifiable }),
		bindScalar(KeyNetworkMode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.NetworkMode }),
		bindScalar(KeyDenialSubject, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.DenialSubject }),
		bindScalar(KeyConfineSignals, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.ConfineSignals) }),
		bindScalar(KeyFailedStages, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.FailedStages) }),
		bindScalar(KeyProcessRunning, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ProcessRunning }),
		bindScalar(KeyRefusedFailedCommands, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.RefusedFailedCommands) }),
		bindScalar(KeyRefusedFailedOperations, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.RefusedFailedOperations) }),
		bindScalar(KeyRefusedStoppedCommands, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.RefusedStoppedCommands) }),
		bindScalar(KeyRefusedStoppedOperations, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.RefusedStoppedOperations) }),
		bindScalar(KeySandboxAdviceApplies, srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SandboxAdviceApplies() }),
		bindScalar(KeySettledProcesses, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.SettledProcesses }),
		bindScalar(KeySettledPrograms, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.SettledPrograms) }),
		bindScalar(KeySettledSandboxed, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SettledSandboxed }),
		bindScalar(KeySettledUnsandboxed, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SettledUnsandboxed }),
		bindScalar(KeySettledAtEnd, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SettledAtEnd }),
		bindScalar(KeySettledAtStop, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SettledAtStop }),
		bindScalar(KeySettledAtTimeLimit, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.SettledAtTimeLimit }),
		bindScalar(KeyOutputLeftOpen, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.OutputLeftOpen }),
		bindScalar(KeyGitTransportCause, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCause }),
		bindScalar(KeyGitTransportOutsideSandbox, FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.GitTransportCause(gc.Execution.GitTransportCause).OutsideSandbox()
			}),
		bindScalar(KeyGitTransportStage, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportStage }),
		bindScalar(KeyGitTransportDestination, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportDestination }),
		bindScalar(KeyGitTransportPort, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPort }),
		bindScalar(KeyGitTransportLoopbackRetryable, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GitTransportLoopbackRetryable }),
		bindScalar(KeyGitTransportPolicyReason, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPolicyReason }),
		bindScalar(KeyGitTransportErrorClass, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportErrorClass }),
		bindScalar(KeyGitTransportCommand, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCommand }),
		bindScalar(KeyGitTransportExitCode, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.GitTransportExitCode }),
		bindScalar(KeyCompletedStages, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.CompletedStages) }),
		bindScalar(KeyGhCredentialStoreRefused, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GHCredentialStoreRefused }),
		bindScalar(KeySshFailureCause, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHFailureCause }),
		bindScalar(KeySshFailureOutsideSandbox, FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.SSHFailureCause(gc.Execution.SSHFailureCause).OutsideSandbox()
			}),
		bindScalar(KeySshStage, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHStage }),
		bindScalar(KeySshDestination, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHDestination }),
		bindScalar(KeySshTrustPath, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHTrustPath }),
		bindScalar(KeySshAgentSocket, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHAgentSocket }),
		bindScalar(KeySshProbedPaths, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.SSHProbedPaths) }),
		bindScalar(KeySshClientIsNativeGit, src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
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
