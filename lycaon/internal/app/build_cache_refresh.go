package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type cacheRefreshLimitsReader interface {
	Effective(ctx context.Context, sess *wire.Session) (settings.SessionLimits, error)
}

// cacheRefreshHeadroomGuard serializes spend reads and headroom reservations
// per root session under one mutex so concurrent sibling leases and concurrent
// settlements cannot grant over-ceiling reservations from stale spend.
type cacheRefreshHeadroomGuard struct {
	mu             sync.Mutex
	reservedByRoot map[string]int64
	sessions       tree.Reader
	limits         cacheRefreshLimitsReader
	tracker        cost.CostTracker
}

func newCacheRefreshHeadroomGuard(
	sessions tree.Reader,
	limits cacheRefreshLimitsReader,
	tracker cost.CostTracker,
) *cacheRefreshHeadroomGuard {
	return &cacheRefreshHeadroomGuard{
		reservedByRoot: make(map[string]int64),
		sessions:       sessions,
		limits:         limits,
		tracker:        tracker,
	}
}

// spendStateLocked reads live session limits and root-session spend.
// Caller must hold g.mu when pairing the read with reservation checks.
func (g *cacheRefreshHeadroomGuard) spendStateLocked(ctx context.Context, sessionID string) (cacherefresh.SpendSettings, int64, string) {
	failClosed := cacherefresh.SpendSettings{EnforceCeiling: true, CeilingNanoUSD: 1}
	trimmedSessionID := strings.TrimSpace(sessionID)
	if trimmedSessionID == "" || g.limits == nil || g.tracker == nil {
		return failClosed, 1, ""
	}
	var sess *wire.Session
	if g.sessions != nil {
		var err error
		sess, err = g.sessions.Get(ctx, trimmedSessionID)
		if err != nil || sess == nil {
			// Missing session evidence fails closed so a configured ceiling is never bypassed.
			return failClosed, 1, ""
		}
	}
	cfg, err := g.limits.Effective(ctx, sess)
	if err != nil {
		return failClosed, 1, ""
	}
	if !cfg.SpendCeilingEnabled {
		return cacherefresh.SpendSettings{EnforceCeiling: false}, 0, ""
	}
	if cfg.SessionSpendCeilingUSD <= 0 {
		return failClosed, 1, ""
	}
	ceilingNano, err := cost.USDToNano(cfg.SessionSpendCeilingUSD)
	if err != nil || ceilingNano <= 0 {
		return failClosed, 1, ""
	}
	rootID := g.resolveRootID(ctx, trimmedSessionID, sess)
	if rootID == "" {
		return failClosed, 1, ""
	}
	summary, err := g.tracker.Summary(ctx, wire.CostScopeSession, rootID, "")
	if err != nil || !summary.Priced() {
		return failClosed, 1, rootID
	}
	return cacherefresh.SpendSettings{
		EnforceCeiling: true,
		CeilingNanoUSD: ceilingNano,
	}, summary.EstimatedNanoUsd, rootID
}

func (g *cacheRefreshHeadroomGuard) resolveRootID(ctx context.Context, sessionID string, sess *wire.Session) string {
	if sess != nil {
		if root := strings.TrimSpace(sess.RootSessionID); root != "" {
			return root
		}
		if strings.TrimSpace(sess.ParentSessionID) == "" {
			return sessionID
		}
	}
	if g.sessions != nil {
		return strings.TrimSpace(tree.RootID(ctx, g.sessions, sessionID))
	}
	return sessionID
}

func (g *cacheRefreshHeadroomGuard) SpendSettings(sessionID string) (cacherefresh.SpendSettings, int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, spent, _ := g.spendStateLocked(context.Background(), sessionID)
	return st, spent
}

func (g *cacheRefreshHeadroomGuard) ReserveHeadroom(sessionID string, missNanoUSD int64) (func(), bool) {
	g.mu.Lock()
	st, currentSpend, rootID := g.spendStateLocked(context.Background(), sessionID)
	if !st.EnforceCeiling {
		g.mu.Unlock()
		return func() {}, true
	}
	if rootID == "" || st.CeilingNanoUSD <= 0 || currentSpend+g.reservedByRoot[rootID]+missNanoUSD > st.CeilingNanoUSD {
		g.mu.Unlock()
		return nil, false
	}
	g.reservedByRoot[rootID] += missNanoUSD
	g.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.reservedByRoot[rootID] -= missNanoUSD
			if g.reservedByRoot[rootID] <= 0 {
				delete(g.reservedByRoot, rootID)
			}
			g.mu.Unlock()
		})
	}, true
}

func sessionPolicyDigest(svc *llm.Service, sess *wire.Session) string {
	var b strings.Builder
	if sess != nil {
		fmt.Fprintf(&b, "mode:%s|posture:%s|root:%s|untrusted:%t", sess.Mode, sess.Posture, strings.TrimSpace(sess.WorkspaceRootID), sess.UntrustedContent)
	}
	if svc != nil && svc.Policy != nil {
		scope := llm.SettingsScopeGlobal
		projectDir := ""
		if sess != nil && strings.TrimSpace(sess.WorkspacePath) != "" {
			scope = llm.SettingsScopeProject
			projectDir = strings.TrimSpace(sess.WorkspacePath)
		}
		if pol, err := svc.Policy.Get(scope, projectDir); err == nil {
			if raw, err := json.Marshal(pol); err == nil {
				sum := sha256.Sum256(raw)
				fmt.Fprintf(&b, "|mp:%x", sum[:8])
			}
		}
	}
	return b.String()
}

// wireCacheRefresh attaches production prompt-cache refresh to llm.Service
// (arming Registry.SetForegroundDecorator) and binds the coordinator's durable
// wait loop so eligible active host waits transfer prefixes and settle/cancel
// on resume, interruption, or session close.
func (b *serveBuilder) wireCacheRefresh() {
	b.wireCacheRefreshWithClock(nil, nil)
}

func (b *serveBuilder) wireCacheRefreshWithClock(clk cacherefresh.Clock, tickCh <-chan time.Time) {
	svc := b.providers.Service
	tracker := b.providers.Costs
	if svc == nil || tracker == nil {
		return
	}
	ledger, ok := tracker.(cost.CallLedger)
	if !ok {
		return
	}
	var sessionReader tree.Reader
	var transcriptRepo sessionstore.TranscriptRepository
	if b.storage.Sessions != nil {
		if b.storage.Sessions.Sessions != nil {
			sessionReader = b.storage.Sessions.Sessions
		}
		transcriptRepo = b.storage.Sessions.Transcript
	}
	var limitsReader cacheRefreshLimitsReader
	if b.sessions != nil && b.sessions.Manager != nil && b.sessions.Manager.Limits != nil {
		limitsReader = b.sessions.Manager.Limits
	}
	headroom := newCacheRefreshHeadroomGuard(sessionReader, limitsReader, tracker)

	buildBaseScope := func(ctx context.Context, sessionID, agentID string) (cacherefresh.ScopeFingerprint, *wire.Session, bool) {
		var sess *wire.Session
		if sessionReader != nil {
			var err error
			sess, err = sessionReader.Get(ctx, strings.TrimSpace(sessionID))
			if err != nil || sess == nil || sess.ArchivedAt != nil || sess.Status == wire.SessionStatusError {
				return cacherefresh.ScopeFingerprint{}, nil, false
			}
		}
		var overrideProvider, overrideModel string
		if sess != nil {
			overrideProvider = strings.TrimSpace(sess.ProviderID)
			overrideModel = strings.TrimSpace(sess.Model)
		}
		scope := svc.LiveScopeForRoute(sessionID, agentID, overrideProvider, overrideModel)
		if scope.ProviderID == "" || scope.Model == "" {
			return cacherefresh.ScopeFingerprint{}, nil, false
		}
		if sess != nil {
			scope.Policy = scope.Policy + "|" + sessionPolicyDigest(svc, sess)
			scope.ProjectID = strings.TrimSpace(sess.ProjectID)
			scope.ParentSessionID = strings.TrimSpace(sess.ParentSessionID)
		}
		return scope, sess, true
	}

	// currentScope captures the immutable origin proof watermarks directly onto
	// CandidatePrefix.Scope at foreground completion (zero evictable latch map).
	currentScope := func(sessionID, agentID string) cacherefresh.ScopeFingerprint {
		ctx := context.Background()
		scope, sess, ok := buildBaseScope(ctx, sessionID, agentID)
		if !ok {
			return cacherefresh.ScopeFingerprint{}
		}
		if sess != nil {
			if transcriptRepo == nil {
				return cacherefresh.ScopeFingerprint{}
			}
			boundOrd, _, _ := svc.OriginPrefixBoundary(sessionID, agentID)
			proof, err := transcriptRepo.PrefixRevision(ctx, sessionID, sessionstore.PrefixRevisionQuery{
				BoundOrd:    boundOrd,
				VerifySince: false,
			})
			if err != nil || !proof.PrefixPresent {
				return cacherefresh.ScopeFingerprint{}
			}
			scope.OriginBoundOrd = proof.BoundOrd
			scope.OriginSeq = proof.CaptureSeq
			scope.OriginPinned = true
			scope.Lineage = fmt.Sprintf("%s|cg:%d|turn:%d|ord:%d|min:%d|seq:%d|br:%s",
				sessionID, sess.CompactionGeneration, sess.CurrentTurn,
				proof.BoundOrd, proof.MinOrd, proof.CaptureSeq, proof.BoundRowDigest)
		}
		return scope
	}

	// verifyScope checks live session, screening policy, and transcript content
	// against the immutable proof pinned on CandidatePrefix.Scope. It NEVER
	// rebaselines when pinned proof or route state is missing/evicted.
	verifyScope := func(sessionID, agentID string, pinned cacherefresh.ScopeFingerprint) cacherefresh.ScopeFingerprint {
		ctx := context.Background()
		scope, sess, ok := buildBaseScope(ctx, sessionID, agentID)
		if !ok {
			return cacherefresh.ScopeFingerprint{}
		}
		if sess != nil {
			if transcriptRepo == nil || !pinned.OriginPinned {
				return cacherefresh.ScopeFingerprint{}
			}
			proof, err := transcriptRepo.PrefixRevision(ctx, sessionID, sessionstore.PrefixRevisionQuery{
				BoundOrd:    pinned.OriginBoundOrd,
				SinceSeq:    pinned.OriginSeq,
				VerifySince: true,
			})
			if err != nil || !proof.PrefixPresent || proof.OriginMutated {
				return cacherefresh.ScopeFingerprint{}
			}
			scope.OriginBoundOrd = pinned.OriginBoundOrd
			scope.OriginSeq = pinned.OriginSeq
			scope.OriginPinned = true
			scope.Lineage = fmt.Sprintf("%s|cg:%d|turn:%d|ord:%d|min:%d|seq:%d|br:%s",
				sessionID, sess.CompactionGeneration, sess.CurrentTurn,
				proof.BoundOrd, proof.MinOrd, pinned.OriginSeq, proof.BoundRowDigest)
		}
		return scope
	}

	ratesFor := func(providerID, model string) cacherefresh.RateSpec {
		est, err := tracker.Estimate(context.Background(), providerID, model, cost.TokenUsage{PromptTokens: 1})
		if err != nil || est.RateSnapshot == nil {
			return cacherefresh.RateSpec{}
		}
		r := est.RateSnapshot
		if r.InputPer1K == nil || r.CacheReadPer1K == nil || r.CacheWritePer1K == nil || r.CacheWrite1HPer1K == nil {
			return cacherefresh.RateSpec{}
		}
		rateCopy := *r
		return cacherefresh.RateSpec{
			Known:                    true,
			BaseInputNanoPerToken:    int64(math.Round(*r.InputPer1K * 1e6)),
			CacheReadNanoPerToken:    int64(math.Round(*r.CacheReadPer1K * 1e6)),
			CacheWrite5MNanoPerToken: int64(math.Round(*r.CacheWritePer1K * 1e6)),
			CacheWrite1HNanoPerToken: int64(math.Round(*r.CacheWrite1HPer1K * 1e6)),
			RateSnapshot:             &rateCopy,
			PricingSource:            est.PricingSource,
			PricedAsOf:               est.PricedAsOf,
		}
	}

	mgr := svc.AttachCacheRefresh(b.startup.ctx, llm.CacheRefreshWiringConfig{
		Clock:           clk,
		TickCh:          tickCh,
		HandoffTTL:      cacherefresh.DefaultHandoffTTL,
		Horizon:         cacherefresh.DefaultRefreshHorizon,
		LeadTime:        cacherefresh.DefaultRefreshLeadTime,
		Ledger:          ledger,
		Tracker:         tracker,
		SpendSettings:   headroom.SpendSettings,
		ReserveHeadroom: headroom.ReserveHeadroom,
		CurrentScope:    currentScope,
		VerifyScope:     verifyScope,
		RatesFor:        ratesFor,
	})
	if b.server.Coordinator != nil && b.server.Coordinator.CoordinatorLoop() != nil {
		b.server.Coordinator.CoordinatorLoop().SetCacheRefresh(mgr)
	}
}
