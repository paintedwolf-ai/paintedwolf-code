package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/pkg/api"
)

type standingSplitRecord struct {
	standingDigest [sha256.Size]byte
	scope          cacherefresh.ScopeFingerprint
	standingTTL    time.Duration
	tokens         int
}

type foregroundRouteRecord struct {
	providerID         string
	model              string
	cacheMode          string
	controls           string
	originPrefixMaxOrd int64
	captureSeq         uint64
}

// OriginPrefixBoundary returns the persisted transcript ordinal cutoff and
// capture generation for the last foreground prefix recorded for (sessionID, agentID).
func (s *Service) OriginPrefixBoundary(sessionID, agentID string) (maxOrd int64, captureSeq uint64, ok bool) {
	if s == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(agentID) == "" {
		return 0, 0, false
	}
	s.cacheRefreshMu.Lock()
	rec, exists := s.cacheRefreshRoutes[sessionID+"|"+agentID]
	s.cacheRefreshMu.Unlock()
	if !exists {
		return 0, 0, false
	}
	return rec.originPrefixMaxOrd, rec.captureSeq, true
}

type approvedRefreshBinding struct {
	scope      cacherefresh.ScopeFingerprint
	providerID string
	identity   uint64
	provider   modelcall.Provider
}

func foregroundControlsKey(ov *modelcall.ThinkingOverride) string {
	if ov == nil {
		return ""
	}
	raw, err := json.Marshal(ov)
	if err != nil {
		return ""
	}
	return string(raw)
}

// LiveScope computes the live ScopeFingerprint for (sessionID, agentID) from the
// originating foreground route verified against live Catalog, provider identity,
// and Service policy revision.
func (s *Service) LiveScope(sessionID, agentID string) cacherefresh.ScopeFingerprint {
	return s.LiveScopeForRoute(sessionID, agentID, "", "")
}

// LiveScopeForRoute computes the live ScopeFingerprint for (sessionID, agentID),
// substituting authoritative session-level providerID/model overrides when non-empty
// and re-verifying live Catalog and provider identity for the resulting provider.
func (s *Service) LiveScopeForRoute(sessionID, agentID, overrideProviderID, overrideModel string) cacherefresh.ScopeFingerprint {
	if s == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(agentID) == "" {
		return cacherefresh.ScopeFingerprint{}
	}
	s.cacheRefreshMu.Lock()
	rec, ok := s.cacheRefreshRoutes[sessionID+"|"+agentID]
	s.cacheRefreshMu.Unlock()
	if !ok || rec.providerID == "" || rec.model == "" {
		return cacherefresh.ScopeFingerprint{}
	}
	providerID := rec.providerID
	if p := strings.TrimSpace(overrideProviderID); p != "" {
		providerID = p
	}
	model := rec.model
	if m := strings.TrimSpace(overrideModel); m != "" {
		model = m
	}
	var route, trust string
	if s.Catalog != nil {
		entry, exists := s.Catalog.Get(providerID)
		if !exists {
			return cacherefresh.ScopeFingerprint{}
		}
		route = strings.TrimSpace(entry.BaseURL)
		trust = strings.TrimSpace(entry.SecretScreenTrust)
	}
	var identity, screenRev uint64
	if s.Registry != nil {
		revision, exists := s.Registry.ProviderIdentityRevision(providerID)
		if !exists {
			return cacherefresh.ScopeFingerprint{}
		}
		identity = revision
		screenRev = s.Registry.OutboundScreenRevision()
	}
	return cacherefresh.ScopeFingerprint{
		ProviderID:     providerID,
		Model:          model,
		CacheNamespace: providerID + "|" + model + "|" + rec.cacheMode,
		Route:          route,
		Credential:     fmt.Sprintf("identity:%d|trust:%s", identity, trust),
		Policy:         fmt.Sprintf("rev:%d|srev:%d", s.cacheRefreshPolicyRev.Load(), screenRev),
		Controls:       rec.controls,
		Lineage:        sessionID,
	}
}

func standingPrefixDigest(req modelcall.CompletionRequest) ([sha256.Size]byte, bool) {
	standingEnd := -1
	for i, m := range req.Messages {
		if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
			standingEnd = i
		}
	}
	if standingEnd < 0 {
		return [sha256.Size]byte{}, false
	}
	type standingMsg struct {
		Role                  api.MessageRole          `json:"role"`
		Content               string                   `json:"content"`
		ContentParts          []api.MessageContentPart `json:"content_parts,omitempty"`
		PromptCacheBreakpoint api.PromptCacheTier      `json:"prompt_cache_breakpoint,omitempty"`
	}
	msgs := make([]standingMsg, 0, standingEnd+1)
	for _, m := range req.Messages[:standingEnd+1] {
		msgs = append(msgs, standingMsg{
			Role:                  m.Role,
			Content:               m.Content,
			ContentParts:          m.ContentParts,
			PromptCacheBreakpoint: m.PromptCacheBreakpoint,
		})
	}
	raw, err := json.Marshal(struct {
		Messages []standingMsg
		Tools    any
	}{msgs, req.Tools})
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(raw), true
}

type wireBytesValidator interface {
	PreparedWireBytes(req modelcall.CompletionRequest) (int, error)
}

type refreshEligibilityChecker interface {
	CheckRefreshEligibility(req modelcall.CompletionRequest) (bool, string)
}

var (
	errRefreshScreenUnavailable = errors.New("cache refresh outbound screen unavailable")
	errRefreshScreenMutated     = errors.New("cache refresh outbound screen mutated approved prefix")
	errRefreshWireUnsupported   = errors.New("cache refresh provider does not support wire byte validation")
	errRefreshProviderRotated   = errors.New("cache refresh approved provider rotated before dispatch")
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
	// VerifyScope, when non-nil, re-verifies live scope against the pinned
	// immutable origin ScopeFingerprint without rebaselining on proof loss.
	VerifyScope func(sessionID, agentID string, pinned cacherefresh.ScopeFingerprint) cacherefresh.ScopeFingerprint
	RatesFor    func(providerID, model string) cacherefresh.RateSpec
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
	resolveProviderWithIdentity, resolveProvider := s.makeRefreshProviderResolver(cfg)
	currentScope := cfg.CurrentScope
	if currentScope == nil {
		currentScope = s.LiveScope
	}
	verifyScope := func(sessionID, agentID string, pinned cacherefresh.ScopeFingerprint) cacherefresh.ScopeFingerprint {
		if cfg.VerifyScope != nil {
			return cfg.VerifyScope(sessionID, agentID, pinned)
		}
		return currentScope(sessionID, agentID)
	}
	maxBytes := cfg.MaxRequestBytes
	if maxBytes <= 0 {
		maxBytes = 2 * 1024 * 1024
	}
	hooks := cacherefresh.Hooks{
		MaxRequestBytes:     maxBytes,
		HandoffTTL:          cfg.HandoffTTL,
		Horizon:             cfg.Horizon,
		LeadTime:            cfg.LeadTime,
		CurrentScope:        currentScope,
		VerifyScope:         cfg.VerifyScope,
		SpendSettings:       cfg.SpendSettings,
		ReserveHeadroom:     cfg.ReserveHeadroom,
		Ledger:              cfg.Ledger,
		Tracker:             cfg.Tracker,
		Screen:              s.makeRefreshScreenHook(cfg, verifyScope, resolveProviderWithIdentity),
		CheckEligibility:    s.makeRefreshEligibilityHook(currentScope, resolveProvider),
		ValidateWirePayload: s.makeRefreshWireValidator(currentScope, resolveProvider),
		TryAdmit:            s.makeRefreshTryAdmitHook(slots, resolveProvider),
		Dispatch:            s.makeRefreshDispatchHook(verifyScope, resolveProviderWithIdentity),
	}
	mgr := cacherefresh.NewManager(cfg.Clock, hooks)
	s.cacheRefreshMu.Lock()
	s.CacheRefresh = mgr
	s.cacheRefreshSlots = slots
	s.cacheRefreshRates = cfg.RatesFor
	s.cacheRefreshScope = currentScope
	s.cacheRefreshStanding = make(map[string]standingSplitRecord)
	s.cacheRefreshRoutes = make(map[string]foregroundRouteRecord)
	s.cacheRefreshDone = mgr.StartScheduler(ctx, cfg.TickCh)
	s.cacheRefreshMu.Unlock()
	if s.Registry != nil {
		s.Registry.SetForegroundDecorator(s.WrapForegroundProvider)
	}
	return mgr
}

type refreshProviderIdentityFn func(providerID string) (modelcall.Provider, uint64, error)
type refreshScopeVerifyFn func(sessionID, agentID string, pinned cacherefresh.ScopeFingerprint) cacherefresh.ScopeFingerprint

func (s *Service) makeRefreshProviderResolver(cfg CacheRefreshWiringConfig) (refreshProviderIdentityFn, func(string) (modelcall.Provider, error)) {
	resolveWithIdentity := func(providerID string) (modelcall.Provider, uint64, error) {
		if cfg.ProviderLookup != nil {
			p, err := cfg.ProviderLookup(providerID)
			if err != nil || p == nil {
				return nil, 0, err
			}
			var identity uint64
			if s.Registry != nil {
				identity, _ = s.Registry.ProviderIdentityRevision(providerID)
			}
			return p, identity, nil
		}
		if s.Registry == nil {
			return nil, 0, context.Canceled
		}
		return s.Registry.rawProviderWithIdentity(providerID)
	}
	resolve := func(providerID string) (modelcall.Provider, error) {
		p, _, err := resolveWithIdentity(providerID)
		return p, err
	}
	return resolveWithIdentity, resolve
}

func (s *Service) makeRefreshScreenHook(
	cfg CacheRefreshWiringConfig,
	verifyScope refreshScopeVerifyFn,
	resolveProviderWithIdentity refreshProviderIdentityFn,
) func(context.Context, modelcall.CompletionRequest) error {
	baseScreen := cfg.Screen
	if baseScreen == nil {
		baseScreen = func(ctx context.Context, req modelcall.CompletionRequest) error {
			if s.Registry == nil || s.Registry.outboundScreen() == nil {
				return errRefreshScreenUnavailable
			}
			flight := cacherefresh.FlightFromContext(ctx)
			if flight == nil {
				return errRefreshScreenUnavailable
			}
			dest := s.resolveScreenDestination(flight.OriginScope.ProviderID)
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
	return func(ctx context.Context, req modelcall.CompletionRequest) error {
		flight := cacherefresh.FlightFromContext(ctx)
		if flight == nil {
			return errRefreshScreenUnavailable
		}
		agentID := foregroundAgentKey(req)
		originScope := flight.OriginScope
		// Verify strictly against the original immutable candidate proof (never re-capturing).
		if verifyScope(req.Debug.SessionID, agentID, originScope) != originScope {
			return errRefreshProviderRotated
		}
		p, identity, err := resolveProviderWithIdentity(originScope.ProviderID)
		if err != nil || p == nil {
			return errRefreshScreenUnavailable
		}
		if err := baseScreen(ctx, req); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Bind the exact screened provider instance, identity, and original
		// immutable candidate proof onto THIS flight only (released unconditionally
		// via defer flight.Release() in Manager.Step on every exit path).
		flight.SetApproved(approvedRefreshBinding{
			scope:      originScope,
			providerID: originScope.ProviderID,
			identity:   identity,
			provider:   p,
		})
		return nil
	}
}

func (s *Service) makeRefreshEligibilityHook(
	currentScope func(sessionID, agentID string) cacherefresh.ScopeFingerprint,
	resolveProvider func(string) (modelcall.Provider, error),
) func(modelcall.CompletionRequest) (bool, string) {
	return func(req modelcall.CompletionRequest) (bool, string) {
		agentID := foregroundAgentKey(req)
		scope := currentScope(req.Debug.SessionID, agentID)
		if s.Refusals != nil && scope.ProviderID != "" {
			if _, refused := s.Refusals.Refused(scope.ProviderID, req.Model); refused {
				return false, "model_refused"
			}
		}
		if s.Capacity != nil && scope.ProviderID != "" && s.Capacity.InCooldown(scope.ProviderID, req.Model) {
			return false, "model_in_cooldown"
		}
		p, err := resolveProvider(scope.ProviderID)
		if err != nil || p == nil {
			return false, "provider_unavailable"
		}
		p = unwrapRefreshProvider(p)
		checker, ok := p.(refreshEligibilityChecker)
		if !ok {
			return false, "provider_refresh_unsupported"
		}
		return checker.CheckRefreshEligibility(req)
	}
}

func (s *Service) makeRefreshWireValidator(
	currentScope func(sessionID, agentID string) cacherefresh.ScopeFingerprint,
	resolveProvider func(string) (modelcall.Provider, error),
) func(modelcall.CompletionRequest) (int, error) {
	return func(req modelcall.CompletionRequest) (int, error) {
		scope := currentScope(req.Debug.SessionID, foregroundAgentKey(req))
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
	}
}

func (s *Service) makeRefreshTryAdmitHook(
	slots *spareSlotTracker,
	resolveProvider func(string) (modelcall.Provider, error),
) func(context.Context, string, string) (func(), bool) {
	return func(ctx context.Context, providerID, model string) (func(), bool) {
		if ctx.Err() != nil {
			return nil, false
		}
		if s.Capacity != nil && s.Capacity.InCooldown(providerID, model) {
			return nil, false
		}
		capKey := providerID
		if p, err := resolveProvider(providerID); err == nil && p != nil {
			if k := modelcall.CapacityKey(p); k != "" {
				capKey = k
			}
		}
		return slots.tryAcquireRefresh(capKey)
	}
}

func (s *Service) makeRefreshDispatchHook(
	verifyScope refreshScopeVerifyFn,
	resolveProviderWithIdentity refreshProviderIdentityFn,
) func(context.Context, modelcall.CompletionRequest) cacherefresh.DispatchResult {
	return func(ctx context.Context, req modelcall.CompletionRequest) cacherefresh.DispatchResult {
		flight := cacherefresh.FlightFromContext(ctx)
		if flight == nil {
			return cacherefresh.DispatchResult{Accepted: false, Err: errRefreshProviderRotated}
		}
		rawBinding, ok := flight.Approved()
		if !ok {
			return cacherefresh.DispatchResult{Accepted: false, Err: errRefreshProviderRotated}
		}
		binding, ok := rawBinding.(approvedRefreshBinding)
		if !ok || binding.provider == nil || binding.scope != flight.OriginScope {
			return cacherefresh.DispatchResult{Accepted: false, Err: errRefreshProviderRotated}
		}
		agentID := foregroundAgentKey(req)
		liveScope := verifyScope(req.Debug.SessionID, agentID, flight.OriginScope)
		if liveScope != flight.OriginScope || liveScope.ProviderID != binding.providerID {
			return cacherefresh.DispatchResult{Accepted: false, Err: errRefreshProviderRotated}
		}
		if _, liveIdentity, err := resolveProviderWithIdentity(liveScope.ProviderID); err != nil || liveIdentity != binding.identity {
			return cacherefresh.DispatchResult{Accepted: false, Err: errRefreshProviderRotated}
		}
		// Unwrap logging/foreground wrappers on the EXACT flight-approved provider
		// instance so refresh calls never dispatch to a rotated provider and never
		// consume another flight's approval.
		p := unwrapRefreshProvider(binding.provider)
		if req.ControlCapture == nil {
			req.ControlCapture = &modelcall.RequestControlCapture{}
		}
		comp, err := p.Complete(ctx, req)
		if errors.Is(err, providerretry.ErrAdmissionClosed) {
			return cacherefresh.DispatchResult{Deferred: true, Err: err}
		}
		// A refresh outcome is slot evidence, read as foreground routing reads it.
		if err != nil {
			s.Capacity.NoteFailure(binding.providerID, req.Model, err)
			accepted := comp != nil || req.ControlCapture.PhysicalAttemptCount() > 0
			return cacherefresh.DispatchResult{Accepted: accepted, Err: err}
		}
		s.Capacity.NoteSuccess(binding.providerID, req.Model)
		if comp == nil {
			return cacherefresh.DispatchResult{Accepted: true, Err: context.Canceled}
		}
		return cacherefresh.DispatchResult{Accepted: true, Usage: comp.Usage}
	}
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
func (p *cacheRefreshForegroundProvider) CapacityGroup() *modelcall.CapacityGroup {
	return modelcall.ProviderCapacity(p.inner)
}
func (p *cacheRefreshForegroundProvider) CloseIdleConnections() {
	closeProviderIdleConnections(p.inner)
}

func (p *cacheRefreshForegroundProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeAdmitted(ctx, req, nil)
}

func (p *cacheRefreshForegroundProvider) completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	if p.service.cacheRefreshSlots != nil && !req.IsCacheRefresh() {
		capKey := modelcall.CapacityKey(p.inner)
		if capKey == "" {
			capKey = p.inner.ID()
		}
		release := p.service.cacheRefreshSlots.enterForeground(capKey)
		defer release()
	}
	started := time.Now().UTC()
	if p.service.CacheRefresh != nil {
		started = p.service.CacheRefresh.Now()
	}
	if p.service.CacheRefresh != nil && !req.IsCacheRefresh() {
		p.service.CacheRefresh.CancelForForeground(req.Debug.SessionID, foregroundAgentKey(req))
	}
	comp, err := completeWithAdmission(ctx, p.inner, req, adm)
	if err == nil && comp != nil && !req.IsCacheRefresh() {
		p.recordForegroundCandidate(req, comp.Usage, started)
	}
	return comp, err
}

func (p *cacheRefreshForegroundProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return p.streamAdmitted(ctx, req, nil)
}

func (p *cacheRefreshForegroundProvider) streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	var release func()
	if p.service.cacheRefreshSlots != nil && !req.IsCacheRefresh() {
		capKey := modelcall.CapacityKey(p.inner)
		if capKey == "" {
			capKey = p.inner.ID()
		}
		release = p.service.cacheRefreshSlots.enterForeground(capKey)
	}
	started := time.Now().UTC()
	if p.service.CacheRefresh != nil {
		started = p.service.CacheRefresh.Now()
	}
	if p.service.CacheRefresh != nil && !req.IsCacheRefresh() {
		p.service.CacheRefresh.CancelForForeground(req.Debug.SessionID, foregroundAgentKey(req))
	}
	ch, err := streamWithAdmission(ctx, p.inner, req, adm)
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
		var recorded bool
		for chunk := range ch {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
			if chunk.Usage.Reported() {
				lastUsage = chunk.Usage
			}
			if chunk.Done && !recorded && streamErr == nil && lastUsage.Reported() && !lastUsage.Incomplete {
				p.recordForegroundCandidate(req, lastUsage, started)
				recorded = true
			}
			if !modelcall.SendChunk(ctx, out, chunk) {
				modelcall.DrainStream(ch)
				return
			}
		}
		if !recorded && streamErr == nil && lastUsage.Reported() && !lastUsage.Incomplete {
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
	var originMaxOrd int64
	lastHistoryIdx := -1
	for i, m := range req.Messages {
		if m.PromptCacheBreakpoint == api.PromptCacheTierHistory {
			lastHistoryIdx = i
		}
	}
	if lastHistoryIdx >= 0 {
		for i := 0; i <= lastHistoryIdx; i++ {
			if req.Messages[i].Ord > originMaxOrd {
				originMaxOrd = req.Messages[i].Ord
			}
		}
	}
	p.service.cacheRefreshMu.Lock()
	if p.service.cacheRefreshRoutes == nil {
		p.service.cacheRefreshRoutes = make(map[string]foregroundRouteRecord)
	}
	if len(p.service.cacheRefreshRoutes) >= 256 {
		clear(p.service.cacheRefreshRoutes)
	}
	routeKey := req.Debug.SessionID + "|" + agentID
	nextSeq := p.service.cacheRefreshRoutes[routeKey].captureSeq + 1
	p.service.cacheRefreshRoutes[routeKey] = foregroundRouteRecord{
		providerID:         p.inner.ID(),
		model:              req.Model,
		cacheMode:          string(policy.Mode),
		controls:           foregroundControlsKey(req.ThinkingOverride),
		originPrefixMaxOrd: originMaxOrd,
		captureSeq:         nextSeq,
	}
	p.service.cacheRefreshMu.Unlock()
	var scope cacherefresh.ScopeFingerprint
	if p.service.cacheRefreshScope != nil {
		scope = p.service.cacheRefreshScope(req.Debug.SessionID, agentID)
	} else {
		scope = p.service.LiveScope(req.Debug.SessionID, agentID)
	}
	standingDigest, hasStandingBoundary := standingPrefixDigest(req)
	if !hasStandingBoundary {
		return
	}
	// Require unambiguous coverage through the history checkpoint (no uncached
	// suffix beyond unmarked tail when history is the final message).
	totalCached := usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	if totalCached <= 0 || usage.PromptTokens <= 0 {
		return
	}
	lastMsg := req.Messages[len(req.Messages)-1]
	if lastMsg.PromptCacheBreakpoint == api.PromptCacheTierHistory && usage.PromptTokens > totalCached {
		// Warm hit at an earlier checkpoint left a suffix uncovered -> decline.
		return
	}
	standingKey := req.Debug.SessionID + "|" + agentID + "|" + scope.ProviderID + "|" + scope.Model
	var standingToks, histDelta int
	switch {
	case usage.CacheCreation1HInputTokens > 0 && usage.CacheReadInputTokens == 0:
		// Cold standing write observed: bind exact 1h standing token count to
		// standing bytes digest, scope, and standing TTL.
		p.service.cacheRefreshMu.Lock()
		if p.service.cacheRefreshStanding == nil {
			p.service.cacheRefreshStanding = make(map[string]standingSplitRecord)
		}
		if len(p.service.cacheRefreshStanding) >= 256 {
			clear(p.service.cacheRefreshStanding)
		}
		p.service.cacheRefreshStanding[standingKey] = standingSplitRecord{
			standingDigest: standingDigest,
			scope:          scope,
			standingTTL:    standingTTL,
			tokens:         usage.CacheCreation1HInputTokens,
		}
		p.service.cacheRefreshMu.Unlock()
		if hist5M <= 0 {
			return
		}
		standingToks = usage.CacheCreation1HInputTokens
		histDelta = hist5M
	case usage.CacheCreation1HInputTokens > 0 && usage.CacheReadInputTokens > 0:
		// Mixed warm read + new 1h write cannot be unambiguously split -> decline.
		return
	default:
		// Warm read (standing + possibly prior 5m history): reuse standing size
		// ONLY when standing bytes digest, standing-relevant scope fields
		// (excluding transcript lineage, which advances on every turn), and
		// standing TTL all match.
		p.service.cacheRefreshMu.Lock()
		rec, ok := p.service.cacheRefreshStanding[standingKey]
		if ok && (rec.standingDigest != standingDigest || !standingScopeEqual(rec.scope, scope) || rec.standingTTL != standingTTL) {
			delete(p.service.cacheRefreshStanding, standingKey)
			ok = false
		}
		p.service.cacheRefreshMu.Unlock()
		if !ok || usage.CacheReadInputTokens < rec.tokens {
			return
		}
		priorHistoryRead := usage.CacheReadInputTokens - rec.tokens
		standingToks = rec.tokens
		histDelta = priorHistoryRead + max(0, hist5M)
		if histDelta <= 0 {
			return
		}
	}
	framingToks := max(0, usage.PromptTokens-totalCached)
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
		HistoryDeltaTokens:       histDelta,
		FramingUncachedTokens:    framingToks,
		Request:                  req,
		Scope:                    scope,
		OriginUsage:              usage,
		Rates:                    rates,
	})
}

func standingScopeEqual(a, b cacherefresh.ScopeFingerprint) bool {
	return a.ProviderID == b.ProviderID &&
		a.Model == b.Model &&
		a.CacheNamespace == b.CacheNamespace &&
		a.Route == b.Route &&
		a.Credential == b.Credential &&
		a.Policy == b.Policy &&
		a.Controls == b.Controls &&
		a.ProjectID == b.ProjectID &&
		a.ParentSessionID == b.ParentSessionID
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
