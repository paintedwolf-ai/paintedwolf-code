package app

import (
	"context"
	"math"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/session/tree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// wireCacheRefresh attaches production prompt-cache refresh to llm.Service
// (arming Registry.SetForegroundDecorator) and binds the coordinator's durable
// wait loop so eligible active host waits transfer prefixes and settle/cancel
// on resume, interruption, or session close.
func (b *serveBuilder) wireCacheRefresh() {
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
	if b.storage.Sessions != nil && b.storage.Sessions.Sessions != nil {
		sessionReader = b.storage.Sessions.Sessions
	}
	rootScopeID := func(ctx context.Context, sessionID string, sess *wire.Session) string {
		if sess != nil && strings.TrimSpace(sess.ParentSessionID) == "" {
			return sessionID
		}
		if sessionReader != nil {
			if root := strings.TrimSpace(tree.RootID(ctx, sessionReader, sessionID)); root != "" {
				return root
			}
		}
		return sessionID
	}
	loadSession := func(ctx context.Context, sessionID string) (*wire.Session, bool) {
		if sessionReader == nil || strings.TrimSpace(sessionID) == "" {
			return nil, false
		}
		sess, err := sessionReader.Get(ctx, sessionID)
		if err != nil || sess == nil {
			return nil, false
		}
		return sess, true
	}
	spendSettings := func(sessionID string) (cacherefresh.SpendSettings, int64) {
		ctx := context.Background()
		if b.sessions == nil || b.sessions.Manager == nil || b.sessions.Manager.Limits == nil {
			return cacherefresh.SpendSettings{}, 0
		}
		sess, _ := loadSession(ctx, sessionID)
		cfg := b.sessions.Manager.Limits.Effective(ctx, sess)
		if !cfg.SpendCeilingEnabled || cfg.SessionSpendCeilingUSD <= 0 {
			return cacherefresh.SpendSettings{EnforceCeiling: false}, 0
		}
		ceilingNano, err := cost.USDToNano(cfg.SessionSpendCeilingUSD)
		if err != nil || ceilingNano <= 0 {
			return cacherefresh.SpendSettings{EnforceCeiling: true, CeilingNanoUSD: 1}, 1
		}
		summary, err := tracker.Summary(ctx, wire.CostScopeSession, rootScopeID(ctx, sessionID, sess), "")
		if err != nil || !summary.Priced() {
			// Fail closed when spend enforcement is active and live spend cannot be read.
			return cacherefresh.SpendSettings{EnforceCeiling: true, CeilingNanoUSD: 1}, 1
		}
		return cacherefresh.SpendSettings{
			EnforceCeiling: true,
			CeilingNanoUSD: ceilingNano,
		}, summary.EstimatedNanoUsd
	}

	var headroomMu sync.Mutex
	reservedByRoot := make(map[string]int64)
	reserveHeadroom := func(sessionID string, missNanoUSD int64) (func(), bool) {
		ctx := context.Background()
		settings, currentSpend := spendSettings(sessionID)
		if !settings.EnforceCeiling || settings.CeilingNanoUSD <= 0 {
			return func() {}, true
		}
		sess, _ := loadSession(ctx, sessionID)
		rootID := rootScopeID(ctx, sessionID, sess)
		headroomMu.Lock()
		if currentSpend+reservedByRoot[rootID]+missNanoUSD > settings.CeilingNanoUSD {
			headroomMu.Unlock()
			return nil, false
		}
		reservedByRoot[rootID] += missNanoUSD
		headroomMu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				headroomMu.Lock()
				reservedByRoot[rootID] -= missNanoUSD
				if reservedByRoot[rootID] <= 0 {
					delete(reservedByRoot, rootID)
				}
				headroomMu.Unlock()
			})
		}, true
	}

	currentScope := func(sessionID, agentID string) cacherefresh.ScopeFingerprint {
		if sessionReader != nil {
			if _, exists := loadSession(context.Background(), sessionID); !exists {
				return cacherefresh.ScopeFingerprint{}
			}
		}
		return svc.LiveScope(sessionID, agentID)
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
		return cacherefresh.RateSpec{
			Known:                    true,
			BaseInputNanoPerToken:    int64(math.Round(*r.InputPer1K * 1e6)),
			CacheReadNanoPerToken:    int64(math.Round(*r.CacheReadPer1K * 1e6)),
			CacheWrite5MNanoPerToken: int64(math.Round(*r.CacheWritePer1K * 1e6)),
			CacheWrite1HNanoPerToken: int64(math.Round(*r.CacheWrite1HPer1K * 1e6)),
		}
	}

	mgr := svc.AttachCacheRefresh(b.startup.ctx, llm.CacheRefreshWiringConfig{
		HandoffTTL:      cacherefresh.DefaultHandoffTTL,
		Horizon:         cacherefresh.DefaultRefreshHorizon,
		LeadTime:        cacherefresh.DefaultRefreshLeadTime,
		Ledger:          ledger,
		Tracker:         tracker,
		SpendSettings:   spendSettings,
		ReserveHeadroom: reserveHeadroom,
		CurrentScope:    currentScope,
		RatesFor:        ratesFor,
	})
	if b.server.Coordinator != nil && b.server.Coordinator.CoordinatorLoop() != nil {
		b.server.Coordinator.CoordinatorLoop().SetCacheRefresh(mgr)
	}
}
