package qualify

import (
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const (
	routeExplicit  = "direct_claude"
	routeAutomatic = "automatic_prefix"
)

// Tariff is the synthetic price table every replay uses, in uncached-input units.
func Tariff() (promptcachesim.PriceSchedule, error) {
	return promptcachesim.SyntheticTariff("synthetic", "0.05", "1.25", "2")
}

// Counter is the shared offline token proxy: four characters per unit.
func Counter() promptcachesim.UnitCounter {
	return promptcachesim.NewFixtureCounter("char4", func(s string) int { return max(1, len(s)/4) })
}

// Profile resolves the provider cache model for a capture route.
func Profile(route, model string, sched promptcachesim.PriceSchedule) (promptcachesim.ResolvedProfile, error) {
	switch route {
	case routeExplicit:
		policy := providerprofile.PromptCachePolicy{
			Profile: "anthropic",
			Mode:    providerprofile.PromptCacheExplicitBreakpoints,
			Lifetime: providerprofile.PromptCacheLifetime{
				Standing: providerprofile.CacheDuration(time.Hour),
				History:  providerprofile.CacheDuration(5 * time.Minute),
			},
		}
		return promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, model,
			promptcachesim.WithPriceSchedule(sched)), nil
	case routeAutomatic:
		policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheAutomaticPrefix}
		return promptcachesim.ResolveProfile(policy, promptcachesim.GrammarOpenAIChat, model,
			promptcachesim.WithPriceSchedule(sched),
			promptcachesim.WithResidency(promptcachesim.ResidencyScenario{
				Name:            "openai_automatic_warm",
				AffinityMode:    "session_key",
				ColdAfter:       10 * time.Minute,
				BlockSizeTokens: 128,
				EvictionPolicy:  "lru",
				ReplicaCount:    1,
			})), nil
	default:
		return promptcachesim.ResolvedProfile{}, fmt.Errorf("unsupported route %q", route)
	}
}

func routePaths(route string) []string {
	switch route {
	case routeExplicit:
		return []string{"/v1/messages", "/messages"}
	case routeAutomatic:
		return []string{"/v1/chat/completions", "/chat/completions"}
	}
	return nil
}

// Step is one replayed exchange.
type Step struct {
	Sequence   int
	StepIndex  int
	Producer   string
	SessionID  string
	TotalInput int
	Read       int
	Uncached   int
	WriteByTTL map[time.Duration]int
	Cost       *big.Rat
	// IdealReuse is the longest prefix, in tokens, this request shares with any
	// earlier request in the same resolved cache namespace whose response had
	// finished when this request arrived, or zero when that prefix is below
	// the provider's minimum cacheable length.
	IdealReuse int
	// IdealFromSession reports whether that best earlier request belongs to the
	// same session.
	IdealFromSession bool
	// VolatileTailMarked counts cache markers placed on the request's final
	// position, which every send replaces.
	VolatileTailMarked int
	TopLevelMarker     bool
}

// Writes is the step's total cache-write tokens.
func (s Step) Writes() int {
	n := 0
	for _, v := range s.WriteByTTL {
		n += v
	}
	return n
}

// Side is one capture's full replay.
type Side struct {
	Steps     []Step
	Cost      *big.Rat
	Integrity []string
}

type position struct {
	key     string
	framing string
	tokens  int
	text    string
	legal   bool
}

type priorSend struct {
	namespace string
	session   string
	published time.Time
	positions []position
}

// causalTiming orders every arrival and finished response on one logical
// timeline: a request arriving after n finished responses comes after the
// n-th finish and before the next. A prefix is published when its response
// finishes, so a request reads only what was finished before it arrived,
// whatever the wall clock said.
func causalTiming(exchanges []Exchange, origin time.Time) ([]promptcachesim.RequestTiming, []string) {
	var reasons []string
	finished := 0
	for i, ex := range exchanges {
		if ex.SentAfterResponses == nil || ex.ResponseRank == nil {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: no causal order recorded", i))
			continue
		}
		if *ex.ResponseRank > 0 {
			finished++
		}
	}
	if len(reasons) > 0 {
		return nil, reasons
	}
	type event struct {
		after, kind, index int
	}
	events := make([]event, 0, 2*len(exchanges))
	rankSeen := make([]bool, finished+1)
	for i, ex := range exchanges {
		after, rank := *ex.SentAfterResponses, *ex.ResponseRank
		switch {
		case after < 0 || after > finished:
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: sent after %d of %d responses", i, after, finished))
		case rank < 0 || rank > finished || (rank > 0 && rankSeen[rank]):
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: response rank %d", i, rank))
		case rank > 0 && rank <= after:
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: response rank %d does not follow its arrival after %d", i, rank, after))
		default:
			events = append(events, event{after: after, kind: 1, index: i})
			if rank > 0 {
				rankSeen[rank] = true
				events = append(events, event{after: rank, kind: 0, index: i})
			}
		}
	}
	if len(reasons) > 0 {
		return nil, reasons
	}
	slices.SortFunc(events, func(a, b event) int {
		if a.after != b.after {
			return a.after - b.after
		}
		if a.kind != b.kind {
			return a.kind - b.kind
		}
		return a.index - b.index
	})
	never := origin.Add(time.Duration(len(events)+1) * time.Millisecond)
	timings := make([]promptcachesim.RequestTiming, len(exchanges))
	for i := range timings {
		timings[i] = promptcachesim.RequestTiming{Publish: never, Complete: never}
	}
	for n, e := range events {
		at := origin.Add(time.Duration(n) * time.Millisecond)
		if e.kind == 1 {
			timings[e.index].Start, timings[e.index].Access = at, at
		} else {
			timings[e.index].Publish, timings[e.index].Complete = at, at
		}
	}
	return timings, nil
}

// Replay runs every exchange of a capture, in recorded order, through a fresh
// simulator on the capture's causal timeline.
func Replay(c Capture, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, account string) (Side, error) {
	origin := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	sim := promptcachesim.NewSimulator(promptcachesim.NewFakeClock(origin))
	side := Side{Cost: new(big.Rat)}
	var priors []priorSend
	paths := routePaths(c.Summary.Route)
	timings, reasons := causalTiming(c.Exchanges, origin)
	if len(reasons) > 0 {
		side.Integrity = reasons
		return side, nil
	}

	for i, ex := range c.Exchanges {
		var reasons []string
		if ex.Sequence != i+1 {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: sequence %d", i, ex.Sequence))
		}
		if ex.Method != http.MethodPost || !slices.Contains(paths, ex.Path) || ex.Route != ex.Method+" "+ex.Path {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: route %q does not match %s", i, ex.Route, c.Summary.Route))
		}
		if c.Summary.RouteID != "" && ex.RouteID != c.Summary.RouteID {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: route_id %q", i, ex.RouteID))
		}
		if ex.Model == "" || ex.Model != c.Summary.Model {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: model %q", i, ex.Model))
		}
		timing := timings[i]
		reqTime := timing.Start
		side.Integrity = append(side.Integrity, reasons...)
		if len(strings.TrimSpace(string(ex.RawBody))) == 0 {
			side.Integrity = append(side.Integrity, fmt.Sprintf("exchange[%d]: empty body", i))
			continue
		}

		// The provider bills the request as sent; the host's tail contract is
		// judged on a second parse that marks the final position volatile.
		parsed, err := parseWire(ex, profile, counter, promptcachesim.ParseOptions{})
		if err != nil {
			side.Integrity = append(side.Integrity, fmt.Sprintf("exchange[%d]: parse: %v", i, err))
			continue
		}
		contract, err := parseWire(ex, profile, counter, promptcachesim.ParseOptions{HasVolatileTail: true})
		if err != nil {
			side.Integrity = append(side.Integrity, fmt.Sprintf("exchange[%d]: parse: %v", i, err))
			continue
		}
		if parsed.Model != c.Summary.Model {
			side.Integrity = append(side.Integrity, fmt.Sprintf("exchange[%d]: wire model %q", i, parsed.Model))
		}

		ns := promptcachesim.Namespace{
			RouteID:        ex.RouteID,
			Endpoint:       ex.Host,
			Model:          parsed.Model,
			AccountScope:   account,
			WorkspaceScope: c.Summary.CellID,
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Namespace: ns,
			Profile:   profile,
			Counter:   counter,
			Parsed:    parsed,
			Timing:    timing,
		})
		if err != nil {
			side.Integrity = append(side.Integrity, fmt.Sprintf("exchange[%d]: simulate: %v", i, err))
			continue
		}
		if err := res.Bins.VerifyConservation(); err != nil {
			return Side{}, fmt.Errorf("exchange[%d]: %w", i, err)
		}
		if res.Cost.Unpriced || res.Cost.BaseEquivalent == nil {
			return Side{}, fmt.Errorf("exchange[%d]: unpriced", i)
		}

		positions := make([]position, len(parsed.Positions))
		for j, p := range parsed.Positions {
			positions[j] = position{key: p.FramingKey + "\x00" + p.ContentHash, framing: p.FramingKey,
				tokens: p.Tokens, text: p.RawText, legal: p.LegalForMarker}
		}
		nsKey := res.Namespace.Key()
		lifetime := cacheLifetime(profile)
		ideal, fromSession := 0, false
		for _, prior := range priors {
			if prior.namespace != nsKey || prior.published.After(reqTime) || prior.published.Add(lifetime).Before(reqTime) {
				continue
			}
			if reusable := reusableTokens(profile, prior.positions, positions, counter); reusable > ideal ||
				(reusable == ideal && prior.session == ex.SessionID) {
				ideal, fromSession = reusable, prior.session == ex.SessionID
			}
		}
		priors = append(priors, priorSend{namespace: nsKey, session: ex.SessionID,
			published: timing.Publish, positions: positions})

		step := Step{
			Sequence:         ex.Sequence,
			StepIndex:        ex.StepIndex,
			Producer:         ex.Producer,
			SessionID:        ex.SessionID,
			TotalInput:       res.Bins.TotalInput,
			Read:             res.Bins.Read,
			Uncached:         res.Bins.Uncached,
			WriteByTTL:       res.Bins.WriteByTTL,
			Cost:             res.Cost.BaseEquivalent,
			IdealReuse:       ideal,
			IdealFromSession: fromSession,
			TopLevelMarker:   contract.TopLevelMarker != nil,
		}
		for _, v := range contract.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				step.VolatileTailMarked++
			}
		}
		side.Steps = append(side.Steps, step)
		side.Cost.Add(side.Cost, res.Cost.BaseEquivalent)
	}
	return side, nil
}

func parseWire(ex Exchange, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, opts promptcachesim.ParseOptions) (*promptcachesim.ParsedRequest, error) {
	if profile.Grammar == promptcachesim.GrammarOpenAIChat {
		return promptcachesim.ParseOpenAIRequest(ex.RawBody, http.Header(ex.Headers), profile, counter, opts)
	}
	return promptcachesim.ParseAnthropicRequest(ex.RawBody, profile, counter, opts)
}

// cacheLifetime is the longest a cached prefix can survive under the profile:
// the longest allowed explicit lifetime, or the automatic route's residency.
func cacheLifetime(profile promptcachesim.ResolvedProfile) time.Duration {
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil && profile.Residency.ColdAfter > 0 {
		return profile.Residency.ColdAfter
	}
	life := max(profile.TTL.FixedTTL, profile.TTL.DefaultTTL)
	for _, ttl := range profile.TTL.AllowedTTLs {
		life = max(life, ttl)
	}
	return life
}

// reusableTokens is the most of cur the provider could serve from a cache
// entry prior wrote, with both requests placing markers optimally under the
// profile's documented rules. Automatic routes cache whole blocks of the
// shared prefix. Explicit routes cache through a marker, which sits only on a
// legal position boundary; one slot in each request and a lookback distance
// of zero suffice, so slot and lookback limits never bind for one prior.
// Either way the prefix must reach the provider minimum and stay within its
// maximum.
func reusableTokens(profile promptcachesim.ResolvedProfile, prior, cur []position, counter promptcachesim.UnitCounter) int {
	var n int
	switch profile.Lookup {
	case promptcachesim.LookupAutomaticPrefix:
		n = sharedPrefixTokens(prior, cur, counter)
		if profile.Residency != nil && profile.Residency.BlockSizeTokens > 0 {
			n -= n % profile.Residency.BlockSizeTokens
		}
	case promptcachesim.LookupExplicitLookback, promptcachesim.LookupExplicitExact:
		total := 0
		for i, p := range cur[:samePositions(prior, cur)] {
			total += p.tokens
			withinMax := !profile.Bounds.Known || profile.Bounds.MaxEligible == 0 || total <= profile.Bounds.MaxEligible
			if p.legal && prior[i].legal && profile.MaxSlots > 0 && withinMax {
				n = total
			}
		}
	default:
		return 0
	}
	if profile.Bounds.Known {
		if n < profile.Bounds.MinEligible {
			return 0
		}
		if profile.Bounds.MaxEligible > 0 && profile.Lookup == promptcachesim.LookupAutomaticPrefix {
			n = min(n, profile.Bounds.MaxEligible)
		}
	}
	return n
}

// samePositions counts the leading positions two requests share exactly.
func samePositions(a, b []position) int {
	n := 0
	for n < len(a) && n < len(b) && a[n].key == b[n].key {
		n++
	}
	return n
}

// sharedPrefixTokens measures the common prefix of two requests: whole equal
// positions, plus the common leading units of the first differing position
// when both have the same framing.
func sharedPrefixTokens(a, b []position, counter promptcachesim.UnitCounter) int {
	n := samePositions(a, b)
	total := 0
	for _, p := range b[:n] {
		total += p.tokens
	}
	if n < len(a) && n < len(b) && a[n].framing == b[n].framing {
		x, xok := counter.SplitUnits(a[n].text)
		y, yok := counter.SplitUnits(b[n].text)
		// A position whose text does not split into exactly its counted units
		// is matched whole or not at all.
		if xok && yok && len(x) == a[n].tokens && len(y) == b[n].tokens {
			k := 0
			for k < len(x) && k < len(y) && x[k] == y[k] {
				k++
			}
			total += k
		}
	}
	return total
}
