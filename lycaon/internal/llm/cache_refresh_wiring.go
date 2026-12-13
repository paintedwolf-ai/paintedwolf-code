package llm

import (
	"context"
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

// AttachCacheRefresh constructs Service.CacheRefresh, binds live provider
// eligibility, final wire byte validation, spare-capacity admission, direct
// non-double-recorded dispatch, and starts the background due scheduler.
func (s *Service) AttachCacheRefresh(ctx context.Context, cfg CacheRefreshWiringConfig) *cacherefresh.Manager {
	if s == nil {
		return nil
	}
	resolveProvider := cfg.ProviderLookup
	if resolveProvider == nil {
		resolveProvider = func(providerID string) (modelcall.Provider, error) {
			if s.Registry == nil {
				return nil, context.Canceled
			}
			return s.Registry.Get(providerID)
		}
	}
	screenFn := cfg.Screen
	if screenFn == nil {
		screenFn = func(ctx context.Context, req modelcall.CompletionRequest) error {
			if s.Registry == nil {
				return nil
			}
			_, err := s.Registry.ScreenOutbound(ctx, ScreenDestination{Model: req.Model}, req)
			return err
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
			scope := cfg.CurrentScope(req.Debug.SessionID, req.Debug.AgentType)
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
			scope := cfg.CurrentScope(req.Debug.SessionID, req.Debug.AgentType)
			p, err := resolveProvider(scope.ProviderID)
			if err != nil || p == nil {
				return 0, err
			}
			if lp, ok := p.(*loggingProvider); ok {
				p = lp.inner
			}
			if v, ok := p.(wireBytesValidator); ok {
				return v.PreparedWireBytes(req)
			}
			return 0, nil
		},
		TryAdmit: func(ctx context.Context, providerID string) (func(), bool) {
			if ctx.Err() != nil {
				return nil, false
			}
			if s.Capacity != nil {
				if err := s.Capacity.Await(ctx, providerID, ""); err != nil {
					return nil, false
				}
			}
			return func() {}, true
		},
		Dispatch: func(ctx context.Context, req modelcall.CompletionRequest) cacherefresh.DispatchResult {
			scope := cfg.CurrentScope(req.Debug.SessionID, req.Debug.AgentType)
			p, err := resolveProvider(scope.ProviderID)
			if err != nil || p == nil {
				return cacherefresh.DispatchResult{Accepted: false, Err: err}
			}
			// Unwrap loggingProvider so refresh calls do not double-record
			// normal foreground provider telemetry or duplicate cost events.
			if lp, ok := p.(*loggingProvider); ok {
				p = lp.inner
			}
			comp, err := p.Complete(ctx, req)
			if err != nil {
				return cacherefresh.DispatchResult{Accepted: comp != nil, Err: err}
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
	s.cacheRefreshRates = cfg.RatesFor
	s.cacheRefreshScope = cfg.CurrentScope
	s.cacheRefreshDone = mgr.StartScheduler(ctx, cfg.TickCh)
	s.mutationMu.Unlock()
	return mgr
}

// WrapForegroundProvider wraps a foreground provider so successful foreground
// completions automatically settle active cache-refresh parks and capture the
// immutable checkpoint prefix for subsequent eligible host waits.
func (s *Service) WrapForegroundProvider(p modelcall.Provider) modelcall.Provider {
	if s == nil || p == nil {
		return p
	}
	return &cacheRefreshForegroundProvider{service: s, inner: p}
}

type cacheRefreshForegroundProvider struct {
	service *Service
	inner   modelcall.Provider
	mu      sync.Mutex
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
	started := time.Now().UTC()
	if p.service.CacheRefresh != nil && !req.IsCacheRefresh() {
		p.service.CacheRefresh.NoteForegroundResume(req.Debug.SessionID, foregroundAgentKey(req))
	}
	ch, err := p.inner.Stream(ctx, req)
	if err != nil || req.IsCacheRefresh() || p.service.CacheRefresh == nil {
		return ch, err
	}
	out := make(chan modelcall.StreamChunk, 64)
	go func() {
		defer close(out)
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
	var rates cacherefresh.RateSpec
	if p.service.cacheRefreshRates != nil {
		rates = p.service.cacheRefreshRates(p.inner.ID(), req.Model)
	}
	standingToks := usage.CacheCreation1HInputTokens
	totalCached := usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	histDelta := max(0, totalCached-standingToks)
	if histDelta == 0 && totalCached > 0 {
		histDelta = totalCached
		standingToks = 0
	}
	mgr.RecordForegroundSuccess(cacherefresh.CandidatePrefix{
		SessionID:                req.Debug.SessionID,
		AgentID:                  agentID,
		OriginStartedAt:          started,
		HistoryTTL:               histTTL,
		StandingCheckpointTokens: standingToks,
		HistoryDeltaTokens:       histDelta,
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
