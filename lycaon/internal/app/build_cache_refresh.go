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
	Effective(ctx context.Context, sess *wire.Session) settings.SessionLimits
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
	cfg := g.limits.Effective(ctx, sess)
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

type latchedPrefixBound struct {
	captureSeq uint64
	maxOrd     int64
}

// boundedPrefixLineageDigest stream-hashes canonical transcript rows with
// Ord <= boundOrd directly into SHA-256 without copying the transcript.
// Messages appended after boundOrd (such as a normal assistant tool-call row
// persisted between foreground return and durable park) do not alter the
// origin prefix digest, while any edit, redaction, or truncation within
// Ord <= boundOrd invalidates it immediately.
func boundedPrefixLineageDigest(ctx context.Context, transcript sessionstore.TranscriptRepository, sessionID string, boundOrd int64) (prefixCount int, resolvedBoundOrd int64, digest string, ok bool) {
	if transcript == nil {
		return 0, 0, "", true
	}
	msgs, err := transcript.GetMessages(ctx, sessionID)
	if err != nil {
		return 0, 0, "", false
	}
	var observedMaxOrd int64
	for i := range msgs {
		if msgs[i].Ord > observedMaxOrd {
			observedMaxOrd = msgs[i].Ord
		}
	}
	if boundOrd <= 0 {
		boundOrd = observedMaxOrd
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	type boundedRow struct {
		ID                   string                        `json:"id"`
		Ord                  int64                         `json:"ord"`
		Seq                  int64                         `json:"seq,omitempty"`
		Role                 wire.MessageRole              `json:"role"`
		Origin               wire.MessageOrigin            `json:"origin,omitempty"`
		Authority            wire.ContentAuthority         `json:"authority,omitempty"`
		TrustTier            wire.ContentTrustTier         `json:"trust_tier,omitempty"`
		Visibility           wire.MessageVisibility        `json:"visibility,omitempty"`
		Content              string                        `json:"content"`
		ContentParts         []wire.MessageContentPart     `json:"content_parts,omitempty"`
		HostSecretRedaction  *wire.HostSecretRedactionMeta `json:"host_secret_redaction,omitempty"`
		ToolCalls            []wire.ToolCall               `json:"tool_calls,omitempty"`
		ToolResult           *wire.ToolResult              `json:"tool_result,omitempty"`
		CompactionCheckpoint bool                          `json:"compaction_checkpoint,omitempty"`
		Breakpoint           wire.PromptCacheTier          `json:"bp,omitempty"`
	}
	for i := range msgs {
		m := &msgs[i]
		if boundOrd > 0 && m.Ord > boundOrd {
			continue
		}
		prefixCount++
		if err := enc.Encode(boundedRow{
			ID:                   m.ID,
			Ord:                  m.Ord,
			Seq:                  m.Seq,
			Role:                 m.Role,
			Origin:               m.Origin,
			Authority:            m.Authority,
			TrustTier:            m.TrustTier,
			Visibility:           m.Visibility,
			Content:              m.Content,
			ContentParts:         m.ContentParts,
			HostSecretRedaction:  m.HostSecretRedaction,
			ToolCalls:            m.ToolCalls,
			ToolResult:           m.ToolResult,
			CompactionCheckpoint: m.CompactionCheckpoint,
			Breakpoint:           m.PromptCacheBreakpoint,
		}); err != nil {
			return 0, 0, "", false
		}
	}
	sum := h.Sum(nil)
	return prefixCount, boundOrd, fmt.Sprintf("%x", sum[:12]), true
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

	var boundMu sync.Mutex
	latchedBounds := make(map[string]latchedPrefixBound)

	currentScope := func(sessionID, agentID string) cacherefresh.ScopeFingerprint {
		ctx := context.Background()
		var sess *wire.Session
		if sessionReader != nil {
			var err error
			sess, err = sessionReader.Get(ctx, strings.TrimSpace(sessionID))
			if err != nil || sess == nil || sess.ArchivedAt != nil || sess.Status == wire.SessionStatusError {
				return cacherefresh.ScopeFingerprint{}
			}
		}
		var overrideProvider, overrideModel string
		if sess != nil {
			overrideProvider = strings.TrimSpace(sess.ProviderID)
			overrideModel = strings.TrimSpace(sess.Model)
		}
		scope := svc.LiveScopeForRoute(sessionID, agentID, overrideProvider, overrideModel)
		if scope.ProviderID == "" || scope.Model == "" {
			return cacherefresh.ScopeFingerprint{}
		}
		if sess != nil {
			scope.Policy = scope.Policy + "|" + sessionPolicyDigest(svc, sess)
			boundOrd, captureSeq, _ := svc.OriginPrefixBoundary(sessionID, agentID)
			boundKey := sessionID + "|" + agentID
			if boundOrd <= 0 {
				boundMu.Lock()
				if prev, ok := latchedBounds[boundKey]; ok && prev.captureSeq == captureSeq {
					boundOrd = prev.maxOrd
				}
				boundMu.Unlock()
			}
			prefixCount, resolvedBoundOrd, txDigest, ok := boundedPrefixLineageDigest(ctx, transcriptRepo, sessionID, boundOrd)
			if !ok {
				return cacherefresh.ScopeFingerprint{}
			}
			if boundOrd <= 0 && resolvedBoundOrd > 0 {
				boundMu.Lock()
				if len(latchedBounds) >= 256 {
					clear(latchedBounds)
				}
				latchedBounds[boundKey] = latchedPrefixBound{captureSeq: captureSeq, maxOrd: resolvedBoundOrd}
				boundMu.Unlock()
			}
			scope.Lineage = fmt.Sprintf("%s|cg:%d|turn:%d|ord:%d|n:%d|tx:%s",
				sessionID, sess.CompactionGeneration, sess.CurrentTurn, resolvedBoundOrd, prefixCount, txDigest)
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
		return cacherefresh.RateSpec{
			Known:                    true,
			BaseInputNanoPerToken:    int64(math.Round(*r.InputPer1K * 1e6)),
			CacheReadNanoPerToken:    int64(math.Round(*r.CacheReadPer1K * 1e6)),
			CacheWrite5MNanoPerToken: int64(math.Round(*r.CacheWritePer1K * 1e6)),
			CacheWrite1HNanoPerToken: int64(math.Round(*r.CacheWrite1HPer1K * 1e6)),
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
		RatesFor:        ratesFor,
	})
	if b.server.Coordinator != nil && b.server.Coordinator.CoordinatorLoop() != nil {
		b.server.Coordinator.CoordinatorLoop().SetCacheRefresh(mgr)
	}
}
