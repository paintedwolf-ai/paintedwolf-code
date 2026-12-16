package qualify

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const (
	routeExplicit  = "direct_claude"
	routeAutomatic = "automatic_prefix"

	producerCoordinator = "coordinator"
	producerWorker      = "worker"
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
	// earlier request in the same cache namespace, or zero when that prefix is
	// below the provider's minimum cacheable length.
	IdealReuse int
	// VolatileTailMarked counts cache markers placed on the request's final
	// position, which every send replaces.
	VolatileTailMarked int
	TopLevelMarker     bool
	// CompletionNotices holds, for each content unit this coordinator send adds
	// to its session, the worker result handles that unit asks the coordinator
	// to acknowledge.
	CompletionNotices [][]string
	// OwedHandles are the unaccounted worker results the send's host progress
	// snapshot lists.
	OwedHandles []string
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
}

type priorSend struct {
	namespace string
	positions []position
}

// Replay runs every exchange of a capture, in recorded order, through a fresh
// simulator.
func Replay(c Capture, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, account string) (Side, error) {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)
	side := Side{Cost: new(big.Rat)}
	var prevTS time.Time
	var priors []priorSend
	lastCoordinator := map[string][]position{}
	paths := routePaths(c.Summary.Route)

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
		reqTime := clock.Now()
		if ts, err := time.Parse(time.RFC3339Nano, ex.Timestamp); err != nil || (!prevTS.IsZero() && ts.Before(prevTS)) {
			reasons = append(reasons, fmt.Sprintf("exchange[%d]: timestamp %q", i, ex.Timestamp))
		} else {
			reqTime = ts
			if len(reasons) == 0 {
				prevTS = ts
			}
		}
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
			Timing: promptcachesim.RequestTiming{
				Start:    reqTime,
				Access:   reqTime,
				Publish:  reqTime.Add(10 * time.Millisecond),
				Complete: reqTime.Add(20 * time.Millisecond),
			},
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
			positions[j] = position{key: p.FramingKey + "\x00" + p.ContentHash, framing: p.FramingKey, tokens: p.Tokens, text: p.RawText}
		}
		nsKey := ns.Key()
		ideal := 0
		for _, prior := range priors {
			if prior.namespace == nsKey {
				ideal = max(ideal, sharedPrefixTokens(prior.positions, positions, counter))
			}
		}
		if profile.Bounds.Known && ideal < profile.Bounds.MinEligible {
			ideal = 0
		}
		priors = append(priors, priorSend{namespace: nsKey, positions: positions})

		step := Step{
			Sequence:       ex.Sequence,
			StepIndex:      ex.StepIndex,
			Producer:       ex.Producer,
			SessionID:      ex.SessionID,
			TotalInput:     res.Bins.TotalInput,
			Read:           res.Bins.Read,
			Uncached:       res.Bins.Uncached,
			WriteByTTL:     res.Bins.WriteByTTL,
			Cost:           res.Cost.BaseEquivalent,
			IdealReuse:     ideal,
			TopLevelMarker: contract.TopLevelMarker != nil,
		}
		for _, v := range contract.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				step.VolatileTailMarked++
			}
		}
		if ex.Producer == producerCoordinator {
			prev := lastCoordinator[ex.SessionID]
			added := positions[samePositions(prev, positions):]
			for _, p := range added {
				if handles := acknowledgedHandles(p.text); len(handles) > 0 {
					step.CompletionNotices = append(step.CompletionNotices, handles)
				}
				step.OwedHandles = appendUnique(step.OwedHandles, owedHandles(p.text)...)
			}
			lastCoordinator[ex.SessionID] = positions
		}
		side.Steps = append(side.Steps, step)
		side.Cost.Add(side.Cost, res.Cost.BaseEquivalent)
		clock.Advance(2 * time.Second)
	}
	return side, nil
}

func parseWire(ex Exchange, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, opts promptcachesim.ParseOptions) (*promptcachesim.ParsedRequest, error) {
	if profile.Grammar == promptcachesim.GrammarOpenAIChat {
		return promptcachesim.ParseOpenAIRequest(ex.RawBody, http.Header(ex.Headers), profile, counter, opts)
	}
	return promptcachesim.ParseAnthropicRequest(ex.RawBody, profile, counter, opts)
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
// positions, plus the common leading text of the first differing position
// when both have the same framing.
func sharedPrefixTokens(a, b []position, counter promptcachesim.UnitCounter) int {
	n := samePositions(a, b)
	total := 0
	for _, p := range b[:n] {
		total += p.tokens
	}
	if n < len(a) && n < len(b) && a[n].framing == b[n].framing {
		x, y := a[n].text, b[n].text
		k := 0
		for k < len(x) && k < len(y) && x[k] == y[k] {
			k++
		}
		if k > 0 {
			if t, err := counter.Count(y[:k]); err == nil {
				total += min(t, b[n].tokens)
			}
		}
	}
	return total
}

var acknowledgeCall = regexp.MustCompile(`acknowledge_results=\["([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})"\]`)

// acknowledgedHandles returns the distinct handles named by the host's exact
// update_progress call strings in one content unit.
func acknowledgedHandles(text string) []string {
	var out []string
	for _, m := range acknowledgeCall.FindAllStringSubmatch(text, -1) {
		out = appendUnique(out, m[1])
	}
	return out
}

// owedHandles reads the handles of the progress snapshot's
// unaccounted_results array.
func owedHandles(text string) []string {
	const field = `"unaccounted_results":`
	var out []string
	for rest := text; ; {
		i := strings.Index(rest, field)
		if i < 0 {
			return out
		}
		rest = rest[i+len(field):]
		var rows []struct {
			Handle string `json:"handle"`
		}
		if err := json.NewDecoder(strings.NewReader(rest)).Decode(&rows); err != nil {
			continue
		}
		for _, r := range rows {
			out = appendUnique(out, r.Handle)
		}
	}
}

func appendUnique(list []string, values ...string) []string {
	for _, v := range values {
		if v != "" && !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}
