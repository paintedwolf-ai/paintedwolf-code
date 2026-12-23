package oar

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/llm/actionenvelope"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
	"github.com/lycaon/lycaon/pkg/api"
)

// ContentObservation combines attributed content with response protocol facts.
type ContentObservation struct {
	Segments []ContentSegment
	// TextAction is a tool call the response wrote as text.
	TextAction      actionenvelope.Observation
	EmptyResponse   *EmptyResponseObservation
	InvalidResponse bool
	// ToolCallUnparsed records a native call the provider dropped as invalid JSON.
	ToolCallUnparsed   bool
	ToolCallDiagnostic failure.ToolCallJSONDiagnostic
}

// EmptyResponseObservation describes the frozen request for a terminal response without usable output.
type EmptyResponseObservation struct {
	ToolsCallable    bool
	StructuredOutput bool
}

// SetContentObservation records response classification without parsing prose.
func (gc *GuardContext) SetContentObservation(observation ContentObservation) {
	gc.SetContentSegments(observation.Segments)
	if observation.EmptyResponse != nil {
		gc.Rejection.RejectObservation = "terminal_empty_response"
		gc.Response = *observation.EmptyResponse
	}
	if observation.InvalidResponse {
		gc.Rejection.RejectObservation = "provider_response_invalid"
	}
	if observation.ToolCallUnparsed {
		gc.Rejection.RejectObservation = "provider_tool_call_unparsed"
		gc.Content.ToolCallDiagnostic = observation.ToolCallDiagnostic
		gc.setObservationFact("reason", string(observation.ToolCallDiagnostic))
	}
	if len(observation.TextAction.Tools) > 0 {
		gc.Rejection.RejectObservation = "text_action_envelope"
		gc.setTextActionFacts(observation.TextAction)
	}
}

// ContentSegment is one host-attributed segment at a content anchor.
type ContentSegment struct {
	Content   string
	Role      string
	Origin    string
	Authority api.ContentAuthority
	TrustTier api.ContentTrustTier
	Source    string
}

// GuardContext composes host fact domains for one anchor occurrence.
type GuardContext struct {
	Invocation         InvocationFacts
	Session            SessionFacts
	Progress           ProgressFacts
	Workflow           WorkflowFacts
	Workers            WorkersFacts
	Grounding          GroundingFacts
	Execution          ExecutionFacts
	Refusals           RefusalsFacts
	Source             SourceFacts
	Access             AccessFacts
	Content            ContentFacts
	Rejection          RejectionFacts
	Response           EmptyResponseObservation
	MCP                MCPFacts
	Counters           CountersFacts
	Credential         CredentialFacts
	lazy               providerState
	FeedbackData       map[string]any
	Anchor             string
	RejectData         map[string]map[string]any
	ObservationData    map[string]any
	ObservedRejectCode policycode.Code
	// Reach is the frozen model request this occurrence's reader acts on.
	Reach        toolreach.Request
	Published    map[string]any
	FromScenario bool
	// ReviewObservation carries authoritative review refusal facts projected by the
	// review producer, isolated from generic ObservationData and Published maps.
	ReviewObservation *reviewdetails.Details
	// SessionRoleObservation carries the authoritative session role projected by
	// the session-role producer, isolated from generic ObservationData and Published maps.
	SessionRoleObservation *SessionRoleObservation
	fixtureReviewValues    map[string]any
	fixtureInputs          map[string]any
	capturedDecl           *EngineDeclaration
}

// CaptureDeclaration pins the engine declaration captured at the start of an occurrence
// so in-flight evaluation and copy rendering do not re-read process-global declarations.
func (gc *GuardContext) CaptureDeclaration(decl *EngineDeclaration) {
	if gc != nil && decl != nil {
		gc.capturedDecl = decl
	}
}

func (gc *GuardContext) effectiveDeclaration() *EngineDeclaration {
	if gc != nil && gc.capturedDecl != nil {
		return gc.capturedDecl
	}
	return InstalledEngineDeclaration()
}

// ClearMCPObservation zeros all MCP structural facts and clears MCPFields.
func (gc *GuardContext) ClearMCPObservation() {
	if gc == nil {
		return
	}
	gc.MCP = MCPFacts{}
}

// FactProvider computes one named fact into gc. Observation only.
type FactProvider func(gc *GuardContext) error

// NewGuardContext returns an empty fact set.
func NewGuardContext() *GuardContext {
	return &GuardContext{
		Invocation: InvocationFacts{ToolArgs: map[string]any{}},
		Access:     AccessFacts{PathOutsideScopeByTool: map[string]bool{}},
		RejectData: map[string]map[string]any{},
		Published:  map[string]any{},
		lazy: providerState{
			providers:      map[string]FactProvider{},
			computed:       map[string]bool{},
			providerErrors: map[string]error{},
			observations:   map[string]lazyObservation{},
		},
	}
}

// RecoveryFactPublisher is a narrow capability bound to the recovery-tools
// producer symbol so callers cannot select an arbitrary provenance string.
type RecoveryFactPublisher struct {
	gc *GuardContext
}

// RecoveryFacts returns the bound lazy publisher for recovery-tool facts.
func (gc *GuardContext) RecoveryFacts() RecoveryFactPublisher {
	return RecoveryFactPublisher{gc: gc}
}

// PublishRecoveryFact records a lazily computed recovery-tool observation under its
// declared typed FactKey and bound recovery-tools producer symbol.
// An executable fact holds a call the reader runs, so it takes only the value
// its encoder built: PublishRecoveryCall or PublishRecoveryCalls.
func PublishRecoveryFact[T any](p RecoveryFactPublisher, key FactKey[T], value T) {
	if oarcopy.IsExecutable(key.Name) {
		panic("oar: executable fact " + key.Name + " needs an encoder-built value")
	}
	p.gc.publishLazyObservation(key.Name, lazyObservation{sourceSymbol: RecoveryToolsSourceSymbol, value: value})
}

// PublishRecoveryCall records the call an executable recovery fact holds. A
// nil call publishes the empty string.
func PublishRecoveryCall(p RecoveryFactPublisher, key FactKey[string], call hostsyntax.Value) {
	if call == nil {
		p.gc.publishLazyObservation(key.Name, lazyObservation{sourceSymbol: RecoveryToolsSourceSymbol, value: ""})
		return
	}
	publishRecoveryCall(p, key.Name, call)
}

// PublishRecoveryCalls records the commands an executable recovery fact lists.
func PublishRecoveryCalls(p RecoveryFactPublisher, key FactKey[[]string], calls []hostsyntax.Shell) {
	publishRecoveryCall(p, key.Name, calls)
}

func publishRecoveryCall(p RecoveryFactPublisher, name string, call any) {
	text, ok := oarcopy.ExecutableText(name, call)
	if !ok {
		panic("oar: fact " + name + " does not take a call of this grammar")
	}
	p.gc.publishLazyObservation(name, lazyObservation{sourceSymbol: RecoveryToolsSourceSymbol, value: text, call: call})
}

// RegisterRecoveryProvider registers a lazy provider for a declared typed recovery FactKey.
func RegisterRecoveryProvider[T any](gc *GuardContext, key FactKey[T], compute func(*GuardContext) T) {
	gc.RegisterProvider(key.Name, func(target *GuardContext) error {
		PublishRecoveryFact(target.RecoveryFacts(), key, compute(target))
		return nil
	})
}

// RegisterRecoveryCall registers a lazy provider for a recovery fact that
// holds one call.
func RegisterRecoveryCall(gc *GuardContext, key FactKey[string], compute func(*GuardContext) hostsyntax.Value) {
	gc.RegisterProvider(key.Name, func(target *GuardContext) error {
		PublishRecoveryCall(target.RecoveryFacts(), key, compute(target))
		return nil
	})
}

// RegisterRecoveryCalls registers a lazy provider for a recovery fact that
// lists commands.
func RegisterRecoveryCalls(gc *GuardContext, key FactKey[[]string], compute func(*GuardContext) []hostsyntax.Shell) {
	gc.RegisterProvider(key.Name, func(target *GuardContext) error {
		PublishRecoveryCalls(target.RecoveryFacts(), key, compute(target))
		return nil
	})
}

// RegisterCanCallProvider registers a lazy provider for a declared can_<tool> recovery fact.
func RegisterCanCallProvider(gc *GuardContext, bareFact string, compute func(*GuardContext) bool) {
	key, ok := generatedCanCallFactKeys[bareFact]
	if !ok {
		panic("oar: undeclared can-call fact " + bareFact)
	}
	RegisterRecoveryProvider(gc, key, compute)
}

func (gc *GuardContext) publishLazyObservation(name string, observation lazyObservation) {
	if gc == nil || strings.TrimSpace(observation.sourceSymbol) == "" || strings.TrimSpace(name) == "" {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	if gc.lazy.observations == nil {
		gc.lazy.observations = map[string]lazyObservation{}
	}
	gc.lazy.observations[strings.TrimSpace(name)] = observation
	gc.lazy.version++
}

func (gc *GuardContext) snapshotLazyObservations() map[string]lazyObservation {
	if gc == nil {
		return nil
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	if len(gc.lazy.observations) == 0 {
		return nil
	}
	out := make(map[string]lazyObservation, len(gc.lazy.observations))
	for k, v := range gc.lazy.observations {
		out[k] = v
	}
	return out
}

// RecoveryCall returns the encoder-built call the named recovery fact holds,
// or false when the fact holds none or is not resolved.
func (gc *GuardContext) RecoveryCall(name string) (any, bool) {
	if gc == nil {
		return nil, false
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	call := gc.lazy.observations[name].call
	return call, call != nil
}

func (gc *GuardContext) lazyVersion() uint64 {
	if gc == nil {
		return 0
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	return gc.lazy.version
}

// RegisterProvider registers a lazy fact provider by published fact name.
func (gc *GuardContext) RegisterProvider(name string, p FactProvider) {
	if gc == nil || p == nil {
		return
	}
	requireDeclaredProvider(name)
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	if gc.lazy.providers == nil {
		gc.lazy.providers = map[string]FactProvider{}
	}
	gc.lazy.providers[name] = p
}

// Ensure runs the named provider once if registered.
func (gc *GuardContext) Ensure(name string) error {
	if gc == nil || name == "" {
		return nil
	}
	gc.lazy.mu.Lock()
	if gc.lazy.computed[name] {
		err := gc.lazy.providerErrors[name]
		gc.lazy.mu.Unlock()
		return err
	}
	if pending := gc.lazy.providerRunning[name]; pending != nil {
		gc.lazy.mu.Unlock()
		<-pending
		gc.lazy.mu.Lock()
		err := gc.lazy.providerErrors[name]
		gc.lazy.mu.Unlock()
		return err
	}
	provider := gc.lazy.providers[name]
	if provider == nil {
		gc.lazy.mu.Unlock()
		return nil
	}
	if gc.lazy.providerRunning == nil {
		gc.lazy.providerRunning = map[string]chan struct{}{}
	}
	pending := make(chan struct{})
	gc.lazy.providerRunning[name] = pending
	gc.lazy.mu.Unlock()
	err := provider(gc)
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	if gc.lazy.computed == nil {
		gc.lazy.computed = map[string]bool{}
	}
	if gc.lazy.providerErrors == nil {
		gc.lazy.providerErrors = map[string]error{}
	}
	// A provider can populate several domains before returning an error.
	gc.lazy.providerCalls++
	gc.lazy.computed[name] = true
	gc.lazy.providerErrors[name] = err
	gc.lazy.version++
	delete(gc.lazy.providerRunning, name)
	close(pending)
	return err
}

// SetCodeRejectResponses records the bounded rejected-response count as the
// code_reject_responses fact.
func (gc *GuardContext) SetCodeRejectResponses(n int64) {
	if gc == nil {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	gc.Counters.CodeRejectResponses = n
}

// SetFruitlessSearchRun records the host-observed consecutive-fruitless-search
// run as the fruitless_search_run fact.
func (gc *GuardContext) SetFruitlessSearchRun(n int64) {
	if gc == nil {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	gc.Counters.FruitlessSearchRun = n
}

// SetRepeatCount records an authoritative host repeat count.
func (gc *GuardContext) SetRepeatCount(n int64) {
	if gc == nil {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	gc.Counters.RepeatCount = n
}

// SetDeferredUnactivated records how many of this surface's deferred tools the
// session has not yet activated.
func (gc *GuardContext) SetDeferredUnactivated(n int64) {
	if gc == nil {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	gc.Counters.DeferredUnactivated = n
}

// SetContentSegments records the structured content occurrence and refreshes
// the aligned content-provenance profile plus the detector-facing text buffer.
func (gc *GuardContext) SetContentSegments(segments []ContentSegment) {
	if gc == nil {
		return
	}
	gc.lazy.mu.Lock()
	defer gc.lazy.mu.Unlock()
	gc.Content.ContentRoles = make([]string, 0, len(segments))
	gc.Content.ContentOrigins = make([]string, 0, len(segments))
	gc.Content.ContentAuthorities = make([]string, 0, len(segments))
	gc.Content.ContentTrustTiers = make([]string, 0, len(segments))
	gc.Content.ContentSources = make([]string, 0, len(segments))
	contents := make([]string, 0, len(segments))
	gc.Content.ContentContainsUntrusted = false
	for _, segment := range segments {
		contents = append(contents, segment.Content)
		gc.Content.ContentRoles = append(gc.Content.ContentRoles, provenanceValue(segment.Role))
		gc.Content.ContentOrigins = append(gc.Content.ContentOrigins, provenanceValue(segment.Origin))
		authority := segment.Authority.Effective()
		trust := segment.TrustTier.Effective()
		gc.Content.ContentAuthorities = append(gc.Content.ContentAuthorities, string(authority))
		gc.Content.ContentTrustTiers = append(gc.Content.ContentTrustTiers, string(trust))
		gc.Content.ContentSources = append(gc.Content.ContentSources, strings.TrimSpace(segment.Source))
		if trust != api.ContentTrustTierTrusted {
			gc.Content.ContentContainsUntrusted = true
		}
	}
	gc.Content.ContentSegmentCount = int64(len(segments))
	gc.Content.Content = strings.Join(contents, "\n")
	gc.Content.ContentSet = true
	gc.Content.ContentLength = int64(len([]rune(gc.Content.Content)))
}

func provenanceValue(value string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return "unknown"
}

// DeriveToolClassFacts records tool identity and its declared contract.
func (gc *GuardContext) DeriveToolClassFacts() {
	if gc == nil {
		return
	}
	classes := gc.Invocation.ResolvedClasses()
	gc.Invocation.ToolIsTask = classes.Task
	gc.Invocation.ToolIsDelegation = classes.Delegation
	gc.Invocation.ToolIsPython, gc.Invocation.ToolIsProgram = classes.Python, classes.Program
	gc.Invocation.ToolIsState = classes.State
	gc.Invocation.ToolIsHandoff = classes.Handoff
	gc.Invocation.ToolPayloadChunkable = classes.PayloadChunkable
	gc.Invocation.ToolChangesFiles = classes.ChangesFiles
	if gc.Session.PermissionProfile == "" {
		gc.Session.PermissionProfile = gc.SessionRole()
	}
}
