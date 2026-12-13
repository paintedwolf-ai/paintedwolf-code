package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
)

type wireBytesValidator interface {
	PreparedWireBytes(req modelcall.CompletionRequest) (int, error)
}

var (
	errRefreshScreenUnavailable = errors.New("cache refresh outbound screen unavailable")
	errRefreshScreenMutated     = errors.New("cache refresh outbound screen mutated approved prefix")
	errRefreshWireUnsupported   = errors.New("cache refresh provider does not support wire byte validation")
)

// CacheRefreshWiringConfig supplies host dependencies for production
// CacheRefresh composition on Service.
type CacheRefreshWiringConfig struct {
	Clock           cacherefresh.Clock
	TickCh          <-chan time.Time
	MaxRequestBytes int
	HandoffTTL      time.Duration
	Horizon         time.Duration
	LeadTime        time.Duration
	Ledger          cost.CallLedger
	Tracker         cost.CostTracker
	SpendSettings   func(sessionID string) (cacherefresh.SpendSettings, int64)
	ReserveHeadroom func(sessionID string, missNanoUSD int64) (func(), bool)
	CurrentScope    func(sessionID, agentID string) cacherefresh.ScopeFingerprint
	RatesFor        func(providerID, model string) cacherefresh.RateSpec
	// ProviderLookup overrides s.Registry.Get when provided (used in isolated tests).
	ProviderLookup func(providerID string) (modelcall.Provider, error)
	// Screen overrides s.Registry.ScreenOutbound when provided.
	Screen func(ctx context.Context, req modelcall.CompletionRequest) error
}

type spareSlotTracker struct {
	mu              sync.Mutex
	fgInFlight      map[string]int
	refreshInFlight map[string]int
}

func newSpareSlotTracker() *spareSlotTracker {
	return &spareSlotTracker{
		fgInFlight:      make(map[string]int),
		refreshInFlight: make(map[string]int),
	}
}

func (t *spareSlotTracker) enterForeground(providerID string) func() {
	t.mu.Lock()
	t.fgInFlight[providerID]++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.fgInFlight[providerID] > 0 {
				t.fgInFlight[providerID]--
			}
			t.mu.Unlock()
		})
	}
}

func (t *spareSlotTracker) tryAcquireRefresh(providerID string) (func(), bool) {
	t.mu.Lock()
	if t.fgInFlight[providerID] > 0 || t.refreshInFlight[providerID] > 0 {
		t.mu.Unlock()
		return nil, false
	}
	t.refreshInFlight[providerID]++
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			if t.refreshInFlight[providerID] > 0 {
				t.refreshInFlight[providerID]--
			}
			t.mu.Unlock()
		})
	}, true
}

func refreshPrefixEqual(a, b modelcall.CompletionRequest) bool {
	ja, errA := json.Marshal(struct {
		Messages any
		Tools    any
	}{a.Messages, a.Tools})
	jb, errB := json.Marshal(struct {
		Messages any
		Tools    any
	}{b.Messages, b.Tools})
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ja, jb)
}

func (s *Service) resolveScreenDestination(providerID string) ScreenDestination {
	dest := ScreenDestination{ID: providerID, ProviderID: providerID}
	if s != nil && s.Catalog != nil {
		if entry, ok := s.Catalog.Get(providerID); ok {
			dest = ScreenDestination{
				ID:         entry.SecretDestinationID(),
				Label:      strings.TrimSpace(entry.Label),
				ProviderID: strings.TrimSpace(entry.ID),
				Trusted:    entry.SecretScreenTrusted(),
			}
		}
	}
	return dest
}

// AttachCacheRefresh constructs Service.CacheRefresh, binds live provider
// eligibility, fail-closed outbound screening, final wire byte validation,
// non-blocking spare-slot reservation, direct non-double-recorded dispatch,
// and starts the background due scheduler.
func (s *Service) AttachCacheRefresh(ctx context.Context, cfg CacheRefreshWiringConfig) *cacherefresh.Manager {
	if s == nil {
		return nil
	}
	slots := newSpareSlotTracker()
	resolveProvider := cfg.ProviderLookup
	if resolveProvider == nil {
		resolveProvider = func(providerID string) (modelcall.Provider, error) {
			if s.Registry == nil {
				return nil, context.Canceled
			}
			return s.Registry.RawProvider(providerID)
		}
	}
	screenFn := cfg.Screen
	if screenFn == nil {
		screenFn = func(ctx context.Context, req modelcall.CompletionRequest) error {
			if s.Registry == nil || s.Registry.outboundScreen() == nil {
				return errRefreshScreenUnavailable
			}
			if cfg.CurrentScope == nil {
				return errRefreshScreenUnavailable
			}
			scope := cfg.CurrentScope(req.Debug.SessionID, foregroundAgentKey(req))
			dest := s.resolveScreenDestination(scope.ProviderID)
			screened, err := s.Registry.ScreenOutbound(ctx, dest, req)
			if err != nil {
				return err
			}
			// Fail closed if outbound screening mutated/redacted the approved prefix:
			// a refresh may never send either an unscreened original or a drifted prefix.
			if !refreshPrefixEqual(req, screened) {
				return errRefreshScreenMutated
			}
			return nil
		}
	}
	maxBytes := cfg.MaxRequestBytes
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	hooks := cacherefresh.Hooks{
		MaxRequestBytes: maxBytes,
		HandoffTTL:      cfg.HandoffTTL,
		Horizon:         cfg.Horizon,
		LeadTime:        cfg.LeadTime,
		CurrentScope:    cfg.CurrentScope,
		SpendSettings:   cfg.SpendSettings,
		ReserveHeadroom: cfg.ReserveHeadroom,
		Ledger:          cfg.Ledger,
		Tracker:         cfg.Tracker,
		Screen:          screenFn,
		CheckEligibility: func(req modelcall.CompletionRequest) (bool, string) {
			if cfg.CurrentScope == nil {
				return false, "scope_unavailable"
			}
			scope := cfg.CurrentScope(req.Debug.SessionID, foregroundAgentKey(req))
			if s.Refusals != nil && scope.ProviderID != "" {
				if _, refused := s.Refusals.Refused(scope.ProviderID, req.Model); refused {
					return false, "model_refused"
				}
			}
			p, err := resolveProvider(scope.ProviderID)
			if err != nil || p == nil {
				return false, "provider_unavailable"
			}
			return anthropic.CheckRefreshEligibility(req, p.Profile().PromptCache)
		},
		ValidateWirePayload: func(req modelcall.CompletionRequest) (int, error) {
			if cfg.CurrentScope == nil {
				return 0, context.Canceled
			}
			scope := cfg.CurrentScope(req.Debug.SessionID, foregroundAgentKey(req))
			p, err := resolveProvider(scope.ProviderID)
			if err != nil || p == nil {
				return 0, err
			}
			p = unwrapRefreshProvider(p)
			v, ok := p.(wireBytesValidator)
			if !ok {
				return 0, errRefreshWireUnsupported
			}
			return v.PreparedWireBytes(req)
		},
		TryAdmit: func(ctx context.Context, providerID string) (func(), bool) {
			if ctx.Err() != nil {
				return nil, false
			}
			if s.Capacity != nil && s.Capacity.InCooldown(providerID, "") {
				return nil, false
			}
			capKey := providerID
			if p, err := resolveProvider(providerID); err == nil && p != nil {
				if k := modelcall.CapacityKey(p); k != "" {
					capKey = k
				}
			}
			return slots.tryAcquireRefresh(capKey)
		},
		Dispatch: func(ctx context.Context, req modelcall.CompletionRequest) cacherefresh.DispatchResult {
			if cfg.CurrentScope == nil {
				return cacherefresh.DispatchResult{Accepted: false, Err: context.Canceled}
			}
			scope := cfg.CurrentScope(req.Debug.SessionID, foregroundAgentKey(req))
			p, err := resolveProvider(scope.ProviderID)
			if err != nil || p == nil {
				return cacherefresh.DispatchResult{Accepted: false, Err: err}
			}
			// Unwrap logging/foreground wrappers so refresh calls do not double-record
			// normal foreground telemetry or duplicate cost events.
			p = unwrapRefreshProvider(p)
			if req.ControlCapture == nil {
				req.ControlCapture = &modelcall.RequestControlCapture{}
			}
			comp, err := p.Complete(ctx, req)
			if err != nil {
				accepted := comp != nil || req.ControlCapture.PhysicalAttemptCount() > 0
				return cacherefresh.DispatchResult{Accepted: accepted, Err: err}
			}
			if comp == nil {
				return cacherefresh.DispatchResult{Accepted: true, Err: context.Canceled}
			}
			return cacherefresh.DispatchResult{Accepted: true, Usage: comp.Usage}
		},
	}
	mgr := cacherefresh.NewManager(cfg.Clock, hooks)
	s.mutationMu.Lock()
	s.CacheRefresh = mgr
	s.cacheRefreshSlots = slots
	s.cacheRefreshRates = cfg.RatesFor
	s.cacheRefreshScope = cfg.CurrentScope
	s.cacheRefreshStanding = make(map[string]int)
	s.cacheRefreshDone = mgr.StartScheduler(ctx, cfg.TickCh)
	s.mutationMu.Unlock()
	if s.Registry != nil {
		s.Registry.SetForegroundDecorator(s.WrapForegroundProvider)
	}
	return mgr
}

func unwrapRefreshProvider(p modelcall.Provider) modelcall.Provider {
	for {
		switch wrapped := p.(type) {
		case *loggingProvider:
			p = wrapped.inner
		case *cacheRefreshForegroundProvider:
			p = wrapped.inner
		default:
			return p
		}
	}
}

// WrapForegroundProvider wraps a foreground provider so successful foreground
// completions automatically settle active cache-refresh parks, reserve active
// foreground slot occupancy (blocking spare-capacity refresh during active
// foreground work), and capture exact checkpoint splits for eligible waits.
func (s *Service) WrapForegroundProvider(p modelcall.Provider) modelcall.Provider {
	if s == nil || p == nil {
		return p
	}
	if _, already := p.(*cacheRefreshForegroundProvider); already {
		return p
	}
	return &cacheRefreshForegroundProvider{service: s, inner: p}
}

type cacheRefreshForegroundProvider struct {
	service *Service
	inner   modelcall.Provider
}

func (p *cacheRefreshForegroundProvider) ID() string { return p.inner.ID() }
func (p *cacheRefreshForegroundProvider) Models() []modelcall.ModelInfo {
	return p.inner.Models()
}
func (p *cacheRefreshForegroundProvider) Profile() providerprofile.Profile {
	return p.inner.Profile()
}
func (p *cacheRefreshForegroundProvider) CloseIdleConnections() {
	closeProviderIdleConnections(p.inner)
}

func (p *cacheRefreshForegroundProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if p.service.cacheRefreshSlots != nil && !req.IsCacheRefresh() {
		capKey := modelcall.CapacityKey(p.inner)
		if capKey == "" {
			capKey = p.inner.ID()
		}
		release := p.service.cacheRefreshSlots.enterForeground(capKey)
		defer release()
	}
	started := time.Now().UTC()
	if p.service.CacheRefresh != nil && !req.IsCacheRefresh() {
		p.service.CacheRefresh.NoteForegroundResume(req.Debug.SessionID, foregroundAgentKey(req))
	}
	comp, err := p.inner.Complete(ctx, req)
	if err == nil && comp != nil && !req.IsCacheRefresh() {
		p.recordForegroundCandidate(req, comp.Usage, started)
	}
	return comp, err
}

func (p *cacheRefreshForegroundProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	var release func()
	if p.service.cacheRefreshSlots != nil && !req.IsCacheRefresh() {
		capKey := modelcall.CapacityKey(p.inner)
		if capKey == "" {
			capKey = p.inner.ID()
		}
		release = p.service.cacheRefreshSlots.enterForeground(capKey)
	}
	started := time.Now().UTC()
	if p.service.CacheRefresh != nil && !req.IsCacheRefresh() {
		p.service.CacheRefresh.NoteForegroundResume(req.Debug.SessionID, foregroundAgentKey(req))
	}
	ch, err := p.inner.Stream(ctx, req)
	if err != nil || req.IsCacheRefresh() || p.service.CacheRefresh == nil {
		if release != nil {
			release()
		}
		return ch, err
	}
	out := make(chan modelcall.StreamChunk, 64)
	go func() {
		defer close(out)
		if release != nil {
			defer release()
		}
		var lastUsage modelcall.TokenUsage
		var streamErr error
		for chunk := range ch {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
			if chunk.Usage.Reported() {
				lastUsage = chunk.Usage
			}
			if !modelcall.SendChunk(ctx, out, chunk) {
				modelcall.DrainStream(ch)
				return
			}
		}
		if streamErr == nil && lastUsage.Reported() && !lastUsage.Incomplete {
			p.recordForegroundCandidate(req, lastUsage, started)
		}
	}()
	return out, nil
}

func (p *cacheRefreshForegroundProvider) recordForegroundCandidate(req modelcall.CompletionRequest, usage modelcall.TokenUsage, started time.Time) {
	mgr := p.service.CacheRefresh
	if mgr == nil || strings.TrimSpace(req.Debug.SessionID) == "" {
		return
	}
	policy := p.inner.Profile().PromptCache.ForModel(req.Model)
	if policy.Mode != providerprofile.PromptCacheExplicitBreakpoints {
		return
	}
	histTTL := policy.Lifetime.History.Duration()
	if histTTL <= 0 {
		return
	}
	standingTTL := policy.Lifetime.Standing.Duration()
	dualTTL := standingTTL > histTTL
	// Require unambiguous checkpoint splits: never convert a cold standing-only
	// write into 100% history, and never count warm standing reads as 5m history.
	if !dualTTL {
		return
	}
	hist5M := usage.CacheCreationInputTokens - usage.CacheCreation1HInputTokens
	agentID := foregroundAgentKey(req)
	var scope cacherefresh.ScopeFingerprint
	if p.service.cacheRefreshScope != nil {
		scope = p.service.cacheRefreshScope(req.Debug.SessionID, agentID)
	} else {
		scope = cacherefresh.ScopeFingerprint{
			ProviderID: p.inner.ID(),
			Model:      req.Model,
		}
	}
	standingKey := req.Debug.SessionID + "|" + agentID + "|" + scope.ProviderID + "|" + scope.Model
	var standingToks, histDelta int
	if usage.CacheCreation1HInputTokens > 0 && usage.CacheReadInputTokens == 0 {
		// Cold standing write observed: record exact 1h standing token count.
		p.service.mutationMu.Lock()
		if p.service.cacheRefreshStanding == nil {
			p.service.cacheRefreshStanding = make(map[string]int)
		}
		p.service.cacheRefreshStanding[standingKey] = usage.CacheCreation1HInputTokens
		p.service.mutationMu.Unlock()
		if hist5M <= 0 {
			// Cold standing-only write (no 5m history created) -> reject.
			return
		}
		standingToks = usage.CacheCreation1HInputTokens
		histDelta = hist5M
	} else {
		// Warm read (standing + possibly prior 5m history): require known standing
		// size so prior 5m history reads are attributed to HistoryDeltaTokens and
		// warm standing is never counted as 5m history.
		p.service.mutationMu.Lock()
		knownStanding, hasStanding := p.service.cacheRefreshStanding[standingKey]
		p.service.mutationMu.Unlock()
		if !hasStanding || usage.CacheReadInputTokens < knownStanding {
			return
		}
		priorHistoryRead := usage.CacheReadInputTokens - knownStanding
		standingToks = knownStanding
		histDelta = priorHistoryRead + max(0, hist5M)
		if histDelta <= 0 {
			return
		}
	}
	framingToks := max(0, usage.PromptTokens-(usage.CacheReadInputTokens+usage.CacheCreationInputTokens))
	var rates cacherefresh.RateSpec
	if p.service.cacheRefreshRates != nil {
		rates = p.service.cacheRefreshRates(p.inner.ID(), req.Model)
	}
	mgr.RecordForegroundSuccess(cacherefresh.CandidatePrefix{
		SessionID:                req.Debug.SessionID,
		AgentID:                  agentID,
		OriginStartedAt:          started,
		HistoryTTL:               histTTL,
		StandingCheckpointTokens: standingToks,
		HistoryDeltaTokens:       hist5M,
		FramingUncachedTokens:    framingToks,
		Request:                  req,
		Scope:                    scope,
		OriginUsage:              usage,
		Rates:                    rates,
	})
}

func foregroundAgentKey(req modelcall.CompletionRequest) string {
	if req.Provenance != nil && strings.TrimSpace(req.Provenance.AgentID) != "" {
		return strings.TrimSpace(req.Provenance.AgentID)
	}
	if strings.TrimSpace(req.Debug.AgentType) != "" {
		return strings.TrimSpace(req.Debug.AgentType)
	}
	return "coordinator"
}

var _ modelcall.Provider = (*cacheRefreshForegroundProvider)(nil)
