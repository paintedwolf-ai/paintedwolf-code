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
	name string,
	typ oarcore.FactType,
	profile string,
	source FactSource,
	app FactApplicability,
	capture CapturePoint,
	absence AbsenceSemantics,
	authority FactAuthority,
	read func(*GuardContext) T,
) domainFactBinding {
	key := NewFactKey[T](name, typ)
	return domainFactBinding{
		profile:      profile,
		hostOnly:     strings.HasPrefix(name, oarcopy.HostFactNamespace+"."),
		registration: ScalarBinding(key, source, app, capture, absence, authority),
		publish: func(sp *SourcePublisher, gc *GuardContext) error {
			return PublishFact(sp, key, read(gc))
		},
	}
}

func bindOptionalScalar[T any](
	name string,
	typ oarcore.FactType,
	profile string,
	source FactSource,
	app FactApplicability,
	capture CapturePoint,
	authority FactAuthority,
	read func(*GuardContext) (T, bool),
) domainFactBinding {
	key := NewFactKey[T](name, typ)
	return domainFactBinding{
		profile:      profile,
		hostOnly:     strings.HasPrefix(name, oarcopy.HostFactNamespace+"."),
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
		bindScalar("tool", oarcore.TypeString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.Tool }),
		bindScalar("tool_args", oarcore.TypeMap, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) map[string]any { return mapOrEmpty(gc.Invocation.ToolArgs) }),
		bindScalar("paintedwolf.pattern_parse_ok", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.PatternParseOK }),
		bindScalar("paintedwolf.arg_validation_errors", oarcore.TypeListString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Invocation.ArgValidationErrors) }),
		bindScalar("paintedwolf.arg_validation_reason", oarcore.TypeString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationReason }),
		bindScalar("paintedwolf.arg_validation_field", oarcore.TypeString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.ArgValidationField }),
		bindScalar("paintedwolf.command_not_argv", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.CommandNotArgv }),
		bindScalar("paintedwolf.http_request_web_page", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestWebPage }),
		bindScalar("paintedwolf.http_request_loopback_other_session", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.HTTPRequestLoopbackOtherSession }),
		bindScalar("paintedwolf.receiving_tool_summarize", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Invocation.Tool == "summarize" }),
		bindScalar("paintedwolf.native_operation", oarcore.TypeString, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Invocation.NativeOperation }),
		bindScalar("paintedwolf.operation", oarcore.TypeString, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string {
				if gc.Invocation.NativeOperation != "" {
					return gc.Invocation.NativeOperation
				}
				return gc.Invocation.Tool
			}),
		bindOptionalScalar("paintedwolf.command_form", oarcore.TypeString, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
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
	return bindScalar(binding.FactName, oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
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
		bindScalar("paintedwolf.unpublished_tool_text_pending", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.UnpublishedToolTextPending }),
		bindScalar("paintedwolf.mid_turn_citations_required", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationsRequired }),
		bindScalar("paintedwolf.mid_turn_citation_attempted", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnCitationAttempted }),
		bindScalar("paintedwolf.mid_turn_evidence_unreadable", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.MidTurnEvidenceUnreadable }),
		bindScalar("paintedwolf.last_assistant", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.LastAssistant }),
		bindScalar("paintedwolf.turn_tools", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Session.TurnTools) }),
		bindScalar("paintedwolf.session_mode", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.SessionMode }),
		bindScalar("paintedwolf.surface", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Surface }),
		bindScalar("paintedwolf.surface_execution_mode", oarcore.TypeString, "", FactSource{Symbol: SessionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return surfaceExecutionMode(gc.Session.Surface) }),
		bindScalar("paintedwolf.scratch_available", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.ScratchAvailable }),
		bindScalar("paintedwolf.surface_may_finish", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.SurfaceMayFinish }),
		bindScalar("paintedwolf.is_host_cycle_turn", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.IsHostCycleTurn }),
		bindScalar("paintedwolf.closeout_surface", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.CloseoutSurface }),
		bindScalar("paintedwolf.pending_user_input", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.PendingUserInput }),
		bindScalar("paintedwolf.stub_valid", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Session.StubValid }),
		bindOptionalScalar("paintedwolf.worker_leg", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Session.WorkerLeg }),
		bindScalar("paintedwolf.phase", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Session.Phase }),
	}
}

func progressDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: ProgressSourceSymbol, Kind: SourceTypedEvent}
	srcDeriv := FactSource{Symbol: ProgressSourceSymbol, Kind: SourcePureDerivation}
	return []domainFactBinding{
		bindScalar("paintedwolf.progress_open_items", oarcore.TypeInt, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Progress.ProgressOpenItems }),
		bindScalar("paintedwolf.progress_has_one_open_item", oarcore.TypeBool, "", srcDeriv, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressOpenItems == 1 }),
		bindScalar("paintedwolf.progress_has_open_steps", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressHasOpenSteps }),
		bindScalar("paintedwolf.progress_reconcile_needed", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressReconcileNeeded }),
		bindScalar("paintedwolf.progress_closure_armed", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressClosureArmed }),
		bindScalar("paintedwolf.progress_gated_tool", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressGatedTool }),
		bindScalar("paintedwolf.progress_missing", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.ProgressMissing }),
		bindScalar("paintedwolf.closeout_has_answer", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutHasAnswer }),
		bindScalar("paintedwolf.closeout_only_repair_directives", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.CloseoutOnlyRepairDirectives }),
		bindScalar("paintedwolf.task_envelope_echo", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.TaskEnvelopeEcho }),
		bindScalar("paintedwolf.verify_required", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyRequired }),
		bindScalar("paintedwolf.verifier_pass", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifierPass }),
		bindScalar("paintedwolf.verify_has_command", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyHasCommand }),
		bindScalar("paintedwolf.verify_declared", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Progress.VerifyDeclared }),
	}
}

func workflowDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: WorkflowSourceSymbol, Kind: SourceLedgerRecord}
	return []domainFactBinding{
		bindScalar("paintedwolf.batch_phase", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.BatchPhase }),
		bindScalar("paintedwolf.batch_closed", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.BatchClosed }),
		bindScalar("paintedwolf.synthesis_wrapup_tool_forbidden", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.SynthesisWrapupToolForbidden }),
		bindScalar("paintedwolf.review_loop_active", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewLoopActive }),
		bindScalar("paintedwolf.batch_ready_ignoring_progress", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.BatchReadyIgnoringProgress }),
		bindScalar("paintedwolf.synthesis_delay_count", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workflow.SynthesisDelayCount }),
		bindScalar("paintedwolf.review_verdict_gate_open", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.ReviewVerdictGateOpen }),
		bindScalar("paintedwolf.verdict_delay_count", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workflow.VerdictDelayCount }),
		bindScalar("paintedwolf.closeout_gates_open", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.CloseoutGatesOpen }),
		bindScalar("paintedwolf.closeout_gate_open_leaves", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.CloseoutGateOpenLeaves }),
		bindScalar("paintedwolf.workflow_report_phase_pending", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.WorkflowReportPhasePending }),
		bindScalar("paintedwolf.phase_obligation_pending", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workflow.PhaseObligationPending }),
		bindScalar("paintedwolf.phase_obligation_kinds", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workflow.PhaseObligationKinds }),
	}
}

func workersDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: WorkersSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar("paintedwolf.ask_worker_writes", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AskWorkerWrites }),
		bindScalar("paintedwolf.workers_idle", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkersIdle }),
		bindScalar("paintedwolf.worker_spawn_blocked", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerSpawnBlocked }),
		bindScalar("paintedwolf.active_worker_count", oarcore.TypeInt, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWorkerCount }),
		bindScalar("paintedwolf.pending_overlay_promote", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PendingOverlayPromote }),
		bindScalar("paintedwolf.path_is_worker_branch", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.PathIsWorkerBranch }),
		bindScalar("paintedwolf.worker_attempted_mutation", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.WorkerAttemptedMutation }),
		bindScalar("paintedwolf.scope_mode", oarcore.TypeString, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.ScopeMode }),
		bindScalar("paintedwolf.profile_mutation_capable", oarcore.TypeBool, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.ProfileMutationCapable }),
		bindScalar("paintedwolf.base_overlay_id", oarcore.TypeString, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Workers.BaseOverlayID }),
		bindScalar("paintedwolf.base_overlay_resolves", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayResolves }),
		bindScalar("paintedwolf.base_overlay_checked", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayChecked }),
		bindScalar("paintedwolf.base_overlay_pending", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.BaseOverlayPending }),
		bindScalar("paintedwolf.active_read_count", oarcore.TypeInt, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveReadCount }),
		bindScalar("paintedwolf.active_write_count", oarcore.TypeInt, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.ActiveWriteCount }),
		bindScalar("paintedwolf.max_workers", oarcore.TypeInt, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWorkers }),
		bindScalar("paintedwolf.max_read_workers", oarcore.TypeInt, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxReadWorkers }),
		bindScalar("paintedwolf.max_write_workers", oarcore.TypeInt, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Workers.MaxWriteWorkers }),
		bindScalar("paintedwolf.agent_is_scout", oarcore.TypeBool, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsScout }),
		bindScalar("paintedwolf.agent_is_implementer", oarcore.TypeBool, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Workers.AgentIsImplementer }),
	}
}

func groundingDomainBindings() []domainFactBinding {
	srcLedger := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceLedgerRecord}
	srcEvent := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceTypedEvent}
	srcCat := FactSource{Symbol: GroundingSourceSymbol, Kind: SourceCatalogProperty}
	return []domainFactBinding{
		bindScalar("paintedwolf.unobserved_cited_paths", oarcore.TypeListString, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedPaths) }),
		bindScalar("paintedwolf.unobserved_cited_urls", oarcore.TypeListString, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedURLs) }),
		bindScalar("paintedwolf.unobserved_cited_handles", oarcore.TypeListString, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Grounding.UnobservedCitedHandles) }),
		bindScalar("paintedwolf.claims_completion", oarcore.TypeBool, "", srcEvent, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ClaimsCompletion }),
		bindScalar("paintedwolf.has_matching_ledger_job", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.HasMatchingLedgerJob }),
		bindScalar("paintedwolf.worker_summary_present", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerSummaryPresent }),
		bindScalar("paintedwolf.worker_artifact_present", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactPresent }),
		bindScalar("paintedwolf.worker_artifact_measured", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.WorkerArtifactMeasured }),
		bindScalar("paintedwolf.citation_unverifiable", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.CitationUnverifiable }),
		bindScalar("paintedwolf.scout_survey_evidence_present", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ScoutSurveyEvidencePresent }),
		bindScalar("paintedwolf.surface_claim_ungrounded", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.SurfaceClaimUngrounded }),
		bindScalar("paintedwolf.page_measure_ungrounded", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.PageMeasureUngrounded }),
		bindScalar("paintedwolf.profile_surveys_project_tree", oarcore.TypeBool, "", srcCat, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.ProfileSurveysProjectTree }),
		bindScalar("paintedwolf.repo_known_empty", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.RepoKnownEmpty }),
		bindScalar("paintedwolf.last_audit_ungrounded", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Grounding.LastAuditUngrounded }),
		// Explicit presence: when authoritative GroundingEscalated is false/unset, diagnostic
		// reason == "grounding_escalated" may still supply it; when true, authoritative wins.
		bindOptionalScalar("paintedwolf.grounding_escalated", oarcore.TypeBool, "", srcLedger, allAnchorsApp, CaptureOccurrence, AuthorityAuthoritative,
			func(gc *GuardContext) (bool, bool) { return true, gc.Grounding.GroundingEscalated }),
	}
}

func executionDomainBindings() []domainFactBinding {
	src := FactSource{Symbol: ExecutionSourceSymbol, Kind: SourceTypedEvent}
	return []domainFactBinding{
		bindScalar("paintedwolf.confine_applied", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ConfineApplied }),
		bindScalar("paintedwolf.network_mode", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.NetworkMode }),
		bindScalar("paintedwolf.denial_subject", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.DenialSubject }),
		bindScalar("paintedwolf.confine_signals", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.ConfineSignals) }),
		bindScalar("paintedwolf.failed_stages", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.FailedStages) }),
		bindScalar("paintedwolf.process_running", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.ProcessRunning }),
		bindScalar("paintedwolf.settled_processes", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.SettledProcesses }),
		bindScalar("paintedwolf.git_transport_cause", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCause }),
		bindScalar("paintedwolf.git_transport_outside_sandbox", oarcore.TypeBool, "", FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.GitTransportCause(gc.Execution.GitTransportCause).OutsideSandbox()
			}),
		bindScalar("paintedwolf.git_transport_stage", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportStage }),
		bindScalar("paintedwolf.git_transport_destination", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportDestination }),
		bindScalar("paintedwolf.git_transport_port", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPort }),
		bindScalar("paintedwolf.git_transport_loopback_retryable", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GitTransportLoopbackRetryable }),
		bindScalar("paintedwolf.git_transport_policy_reason", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportPolicyReason }),
		bindScalar("paintedwolf.git_transport_error_class", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportErrorClass }),
		bindScalar("paintedwolf.git_transport_command", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.GitTransportCommand }),
		bindScalar("paintedwolf.git_transport_exit_code", oarcore.TypeInt, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) int64 { return gc.Execution.GitTransportExitCode }),
		bindScalar("paintedwolf.completed_stages", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.CompletedStages) }),
		bindScalar("paintedwolf.gh_credential_store_refused", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool { return gc.Execution.GHCredentialStoreRefused }),
		bindScalar("paintedwolf.ssh_failure_cause", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHFailureCause }),
		bindScalar("paintedwolf.ssh_failure_outside_sandbox", oarcore.TypeBool, "", FactSource{Symbol: ExecutionSourceSymbol, Kind: SourcePureDerivation}, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) bool {
				return confine.SSHFailureCause(gc.Execution.SSHFailureCause).OutsideSandbox()
			}),
		bindScalar("paintedwolf.ssh_stage", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHStage }),
		bindScalar("paintedwolf.ssh_destination", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHDestination }),
		bindScalar("paintedwolf.ssh_trust_path", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHTrustPath }),
		bindScalar("paintedwolf.ssh_agent_socket", oarcore.TypeString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) string { return gc.Execution.SSHAgentSocket }),
		bindScalar("paintedwolf.ssh_probed_paths", oarcore.TypeListString, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
			func(gc *GuardContext) []string { return strList(gc.Execution.SSHProbedPaths) }),
		bindScalar("paintedwolf.ssh_client_is_native_git", oarcore.TypeBool, "", src, allAnchorsApp, CaptureOccurrence, AbsenceZeroDefault, AuthorityAuthoritative,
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
