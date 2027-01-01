package webresearch

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// ErrProviderPaced is returned when a provider-level gate blocks a call.
var ErrProviderPaced = errors.New("provider paced")

// ProviderQuotaStore persists daily provider call counters.
type ProviderQuotaStore interface {
	ReserveProviderQuota(ctx context.Context, providerID, utcDay string, cap int) (bool, error)
}

type clockFunc func() time.Time

type providerGate struct {
	providerID string
	pacing     PacingSpec
	quota      ProviderQuotaStore
	now        clockFunc

	mu sync.Mutex
	turnLine
	coolUntil time.Time
}

type turnKindCtxKey struct{}

func withTurnKind(ctx context.Context, kind turnKind) context.Context {
	return context.WithValue(ctx, turnKindCtxKey{}, kind)
}

func turnKindFrom(ctx context.Context) turnKind {
	kind, _ := ctx.Value(turnKindCtxKey{}).(turnKind)
	return kind
}

func newProviderGate(providerID string, pacing *PacingSpec, quota ProviderQuotaStore, now clockFunc) *providerGate {
	g := &providerGate{providerID: providerID, quota: quota, now: now}
	if now == nil {
		g.now = time.Now
	}
	if pacing != nil {
		g.pacing = *pacing
		g.interval = time.Duration(pacing.MinIntervalMS) * time.Millisecond
	}
	return g
}

// acquire waits for the provider's next paced start. A turn that comes after
// the search's end is refused at once, and so is a shorter query that the
// search's own query still holds back: it is no reason to lengthen a search.
func (g *providerGate) acquire(ctx context.Context, authenticated bool) error {
	if g == nil || authenticated || !g.pacingEnabled() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	kind, waits := turnKindFrom(ctx), turnWaitsFrom(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	turn := g.joinLocked(statsFrom(ctx), kind)
	defer g.leaveLocked(turn)
	for {
		now := g.now()
		if ctx.Err() != nil || now.Before(g.coolUntil) {
			return ErrProviderPaced
		}
		place := g.placeLocked(turn, now)
		if kind == turnForShorterQuery && place.alone.After(now) {
			return ErrProviderPaced
		}
		if deadline, ok := turnDeadline(ctx); ok && place.due.After(deadline) {
			return ErrProviderPaced
		}
		if place.ahead == 0 && !place.due.After(now) {
			return g.startLocked(ctx, turn, now)
		}
		waits.add(1)
		g.mu.Unlock()
		awaitTurn(ctx, turn, place.due.Sub(now))
		g.mu.Lock()
		waits.add(-1)
	}
}

func (g *providerGate) startLocked(ctx context.Context, turn *lineTurn, now time.Time) error {
	if g.pacing.DailyCap > 0 && g.quota != nil {
		ok, err := g.quota.ReserveProviderQuota(ctx, g.providerID, ProviderQuotaDayUTC(now), g.pacing.DailyCap)
		if err != nil {
			return err
		}
		if !ok {
			return ErrProviderPaced
		}
	}
	g.turnLine.startLocked(turn, now)
	return nil
}

func (g *providerGate) coolDown() {
	if g == nil || !g.pacingEnabled() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	cool := g.pacing.Cooldown429S
	if cool <= 0 {
		cool = 900
	}
	g.coolUntil = g.now().Add(time.Duration(cool) * time.Second)
	g.recheckLocked()
}

func (g *providerGate) resetCooldown() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.coolUntil = time.Time{}
	g.mu.Unlock()
}

func (g *providerGate) pacingEnabled() bool {
	return g.pacing.MinIntervalMS > 0 || g.pacing.DailyCap > 0 || g.pacing.Cooldown429S > 0
}

// ProviderQuotaDayUTC formats the UTC day key for quota counters.
func ProviderQuotaDayUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02")
}

func providerAuthenticated(entry CatalogEntry, s Settings) bool {
	return credentialSlot(entry) != "" && strings.TrimSpace(s.Keys[entry.ID]) != ""
}

type gatedSearchProvider struct {
	inner SearchProvider
	gate  *providerGate
	entry CatalogEntry
}

func (p *gatedSearchProvider) ID() string { return p.inner.ID() }

func (p *gatedSearchProvider) Configured(s Settings) bool { return p.inner.Configured(s) }

func (p *gatedSearchProvider) Search(ctx context.Context, s Settings, query string, maxResults int) providerOutcome {
	if p.gate != nil {
		if err := p.gate.acquire(ctx, providerAuthenticated(p.entry, s)); err != nil {
			if errors.Is(err, ErrProviderPaced) {
				return providerOutcome{
					providerID: p.inner.ID(),
					reason:     ReasonPaced,
					detail:     "not asked: no turn within its pacing or quota",
				}
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return providerOutcome{
					providerID: p.inner.ID(),
					reason:     ReasonCut,
					detail:     err.Error(),
				}
			}
			return providerOutcome{
				providerID: p.inner.ID(),
				reason:     ReasonParseError,
				detail:     err.Error(),
			}
		}
	}
	out := p.inner.Search(ctx, s, query, maxResults)
	if out.reason == OutcomeReason(ErrorRateLimited) || out.gateCooldown {
		p.gate.coolDown()
	}
	return out
}
