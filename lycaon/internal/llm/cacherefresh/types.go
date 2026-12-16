package cacherefresh

import (
	"context"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/pricing"
)

type flightContextKey struct{}

// FlightBinding binds an approved provider/generation handle strictly to one
// in-flight refresh attempt and its immutable OriginScope. Step defers Release()
// unconditionally so provider references are never leaked on suppression or
// cancellation, and concurrent/superseded flights for the same agent can never
// consume each other's approval.
type FlightBinding struct {
	Gen         uint64
	OriginScope ScopeFingerprint
	mu          sync.Mutex
	approved    any
	released    bool
}

func withFlight(ctx context.Context, f *FlightBinding) context.Context {
	return context.WithValue(ctx, flightContextKey{}, f)
}

// FlightFromContext returns the active FlightBinding for this refresh attempt.
func FlightFromContext(ctx context.Context) *FlightBinding {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(flightContextKey{}).(*FlightBinding)
	return f
}

// SetApproved stores the flight-scoped approval payload unless already released.
func (f *FlightBinding) SetApproved(v any) {
	if f == nil {
		return
	}
	f.mu.Lock()
	if !f.released {
		f.approved = v
	}
	f.mu.Unlock()
}

// Approved returns the flight-scoped approval payload if bound and not released.
func (f *FlightBinding) Approved() (any, bool) {
	if f == nil {
		return nil, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.released || f.approved == nil {
		return nil, false
	}
	return f.approved, true
}

// Release unconditionally drops any held provider reference for this flight.
func (f *FlightBinding) Release() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.released = true
	f.approved = nil
	f.mu.Unlock()
}

// DefaultRefreshLeadTime is the conservative scheduling offset before TTL expiry.
const DefaultRefreshLeadTime = 30 * time.Second

// DefaultRefreshHorizon caps proactive refreshes strictly before one hour from
// the originating foreground dispatch start.
const DefaultRefreshHorizon = time.Hour

// DefaultHandoffTTL bounds how long a foreground candidate prefix may live in
// transient memory waiting to transfer into an eligible park lease.
const DefaultHandoffTTL = 30 * time.Second

// WaitTriggerKind classifies a host wait trigger for Decision 004 eligibility.
type WaitTriggerKind string

const (
	TriggerSessionProgram   WaitTriggerKind = "session_program"
	TriggerLocalProcess     WaitTriggerKind = "local_process"
	TriggerWorkerCompletion WaitTriggerKind = "worker_completion"

	// Ineligible wait triggers per Decision 004.
	TriggerGenericTimer      WaitTriggerKind = "generic_timer"
	TriggerWatch             WaitTriggerKind = "watch"
	TriggerHTTPPortReadiness WaitTriggerKind = "http_port_readiness"
	TriggerHumanApproval     WaitTriggerKind = "human_approval"
	TriggerHumanQuestion     WaitTriggerKind = "human_question"
	TriggerIdleChat          WaitTriggerKind = "idle_chat"
	TriggerExternalWait      WaitTriggerKind = "external_wait"
)

// IsEligibleTrigger reports whether kind is an eligible active host wait trigger.
func IsEligibleTrigger(kind WaitTriggerKind) bool {
	switch kind {
	case TriggerSessionProgram, TriggerLocalProcess, TriggerWorkerCompletion:
		return true
	case TriggerGenericTimer, TriggerWatch, TriggerHTTPPortReadiness,
		TriggerHumanApproval, TriggerHumanQuestion, TriggerIdleChat, TriggerExternalWait:
		return false
	default:
		return false
	}
}

// Lease identifies an active durable park lease owned by one session agent.
type Lease struct {
	SessionID string
	AgentID   string
	LeaseID   string
	Triggers  []WaitTriggerKind
}

// IsEligible reports whether every trigger in this lease qualifies for
// proactive prompt-cache refresh. Mixed subscriptions qualify only when every
// possible trigger qualifies.
func (l Lease) IsEligible() bool {
	if l.SessionID == "" || l.AgentID == "" || l.LeaseID == "" || len(l.Triggers) == 0 {
		return false
	}
	for _, tr := range l.Triggers {
		if !IsEligibleTrigger(tr) {
			return false
		}
	}
	return true
}

// ScopeFingerprint captures the immutable route, credential, model, controls,
// policy, and lineage identity of the originating foreground dispatch, plus the
// pinned origin-prefix proof watermarks so verification never rebaselines on loss.
type ScopeFingerprint struct {
	ProviderID      string
	Model           string
	CacheNamespace  string
	Route           string
	Credential      string
	Policy          string
	Controls        string
	Lineage         string
	ProjectID       string
	ParentSessionID string
	OriginBoundOrd  int64
	OriginSeq       int64
	OriginPinned    bool
}

// RateSpec holds known per-token nano-USD rates with separate 1h standing and
// 5m history cache write rates for exact full-miss headroom and break-even math.
type RateSpec struct {
	Known                    bool
	BaseInputNanoPerToken    int64
	CacheReadNanoPerToken    int64
	CacheWrite5MNanoPerToken int64
	CacheWrite1HNanoPerToken int64
	RateSnapshot             *pricing.Rate
	PricingSource            string
	PricedAsOf               time.Time
}

// SpendSettings reflects user spend-ceiling enforcement settings.
type SpendSettings struct {
	EnforceCeiling bool
	CeilingNanoUSD int64
}

// CandidatePrefix holds the bounded transient prefix captured from the last
// eligible successful foreground dispatch. StandingCheckpointTokens (1h warm
// tier) and HistoryDeltaTokens (5m history tier beyond standing) are tracked
// separately so foreground savings exclude already-warm standing tokens.
type CandidatePrefix struct {
	SessionID                string
	AgentID                  string
	OriginStartedAt          time.Time
	HistoryTTL               time.Duration
	StandingCheckpointTokens int
	HistoryDeltaTokens       int
	FramingUncachedTokens    int
	RequestByteSize          int
	Request                  modelcall.CompletionRequest
	Scope                    ScopeFingerprint
	OriginUsage              modelcall.TokenUsage
	Rates                    RateSpec
}

// TotalCheckpointTokens returns the cumulative token coverage through the
// history checkpoint (standing + history delta).
func (p CandidatePrefix) TotalCheckpointTokens() int {
	return p.StandingCheckpointTokens + p.HistoryDeltaTokens
}

// Clock abstracts time for deterministic ManualClock tests.
type Clock interface {
	Now() time.Time
}

// DispatchResult reports the outcome of one non-generating max_tokens=0 refresh
// provider call.
type DispatchResult struct {
	Accepted bool
	// Deferred means nothing was sent because shared admission was closed;
	// the park keeps refreshing once it reopens.
	Deferred bool
	Usage    modelcall.TokenUsage
	Err      error
}

// Hooks connects the refresh manager to existing host eligibility, screening,
// spare-capacity try-admission, spend headroom, and cost accounting boundaries.
// All hooks are required; Step fails closed if any critical hook is nil.
type Hooks struct {
	MaxRequestBytes int
	HandoffTTL      time.Duration
	Horizon         time.Duration
	LeadTime        time.Duration

	// CheckEligibility re-validates provider, model, controls, and policy at dispatch.
	CheckEligibility func(req modelcall.CompletionRequest) (bool, string)
	// ValidateWirePayload validates the final serialized provider wire payload
	// and returns its exact byte count against MaxRequestBytes before dispatch.
	ValidateWirePayload func(req modelcall.CompletionRequest) (int, error)
	// CurrentScope returns the live ScopeFingerprint for (sessionID, agentID) at capture.
	CurrentScope func(sessionID, agentID string) ScopeFingerprint
	// VerifyScope, when non-nil, verifies live scope against the immutable pinned
	// origin ScopeFingerprint from CandidatePrefix without rebaselining on proof loss.
	VerifyScope func(sessionID, agentID string, pinned ScopeFingerprint) ScopeFingerprint
	// Screen runs outbound secret screening before send.
	Screen func(ctx context.Context, req modelcall.CompletionRequest) error
	// TryAdmit attempts non-blocking spare-capacity admission for (providerID, model).
	// Returns (release, true) when spare capacity was acquired, or (nil, false) when busy or cooled down.
	TryAdmit func(ctx context.Context, providerID, model string) (release func(), ok bool)
	// SpendSettings returns current user spend-ceiling settings and current spend.
	SpendSettings func(sessionID string) (settings SpendSettings, currentSpendNanoUSD int64)
	// ReserveHeadroom reserves full-miss headroom when spend enforcement is active.
	ReserveHeadroom func(sessionID string, missNanoUSD int64) (release func(), ok bool)
	// Ledger records BeginCall / MarkCallUnknown / VoidCall for accepted calls.
	Ledger cost.CallLedger
	// Tracker records actual usage for settled calls.
	Tracker cost.CostTracker
	// Dispatch executes the single non-streaming max_tokens=0 refresh call.
	Dispatch func(ctx context.Context, req modelcall.CompletionRequest) DispatchResult
}

// RefreshOutcome summarizes one refresh attempt or suppression decision.
type RefreshOutcome struct {
	Attempted    bool
	Succeeded    bool
	Suppressed   bool
	EndedForPark bool
	Reason       string
	CallID       string
	Usage        modelcall.TokenUsage
	CostNanoUSD  int64
}
