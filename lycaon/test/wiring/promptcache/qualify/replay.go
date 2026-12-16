package qualify

import (
	"crypto/sha256"
	"encoding/hex"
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
	// earlier request in the same resolved cache namespace whose response was
	// published before this request started, or zero when that prefix is below
	// the provider's minimum cacheable length.
	IdealReuse int
	// IdealFromSession reports whether that best earlier request belongs to the
	// same session.
	IdealFromSession bool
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
	// Occurrences lists, for every content unit of a coordinator send that
	// names a completion, how often it names each one.
	Occurrences []UnitOccurrences
}

// UnitOccurrences counts completion identities in one content unit.
type UnitOccurrences struct {
	Unit    int            `json:"unit"`
	Role    string         `json:"role"`
	New     bool           `json:"new"`
	Label   string         `json:"label"`
	Handles map[string]int `json:"handles"`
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

// Replay runs every exchange of a capture, in recorded order, through a fresh
// simulator.
func Replay(c Capture, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, account string) (Side, error) {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)
	side := Side{Cost: new(big.Rat)}
	var prevTS time.Time
	var priors []priorSend
	seenUnits := map[string]map[string]bool{}
	coordinatorUnits := map[int][]contentUnit{}
	var handles []string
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
			published: reqTime.Add(10 * time.Millisecond), positions: positions})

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
		if ex.Producer == producerCoordinator {
			seen := seenUnits[ex.SessionID]
			if seen == nil {
				seen = map[string]bool{}
				seenUnits[ex.SessionID] = seen
			}
			units := contentUnits(ex.RawBody)
			for _, u := range units {
				handles = appendUnique(handles, acknowledgedHandles(u.text)...)
				handles = appendUnique(handles, owedHandles(u.text)...)
			}
			coordinatorUnits[len(side.Steps)] = units
			for i := range units {
				units[i].isNew = !seen[units[i].key]
				if !units[i].isNew {
					continue
				}
				seen[units[i].key] = true
				if found := acknowledgedHandles(units[i].text); len(found) > 0 {
					step.CompletionNotices = append(step.CompletionNotices, found)
				}
				step.OwedHandles = appendUnique(step.OwedHandles, owedHandles(units[i].text)...)
			}
		}
		side.Steps = append(side.Steps, step)
		side.Cost.Add(side.Cost, res.Cost.BaseEquivalent)
		clock.Advance(2 * time.Second)
	}
	// Completion identities are counted on every unit once the capture's whole
	// set is known.
	for idx, units := range coordinatorUnits {
		for i, u := range units {
			counts := map[string]int{}
			for _, h := range handles {
				if n := strings.Count(u.text, h); n > 0 {
					counts[h] = n
				}
			}
			if len(counts) == 0 {
				continue
			}
			label, _, _ := strings.Cut(strings.TrimSpace(u.text), "\n")
			if len(label) > 60 {
				label = label[:60]
			}
			side.Steps[idx].Occurrences = append(side.Steps[idx].Occurrences,
				UnitOccurrences{Unit: i, Role: u.role, New: u.isNew, Label: label, Handles: counts})
		}
	}
	return side, nil
}

func parseWire(ex Exchange, profile promptcachesim.ResolvedProfile, counter promptcachesim.UnitCounter, opts promptcachesim.ParseOptions) (*promptcachesim.ParsedRequest, error) {
	if profile.Grammar == promptcachesim.GrammarOpenAIChat {
		return promptcachesim.ParseOpenAIRequest(ex.RawBody, http.Header(ex.Headers), profile, counter, opts)
	}
	return promptcachesim.ParseAnthropicRequest(ex.RawBody, profile, counter, opts)
}

type contentUnit struct {
	key   string
	role  string
	text  string
	isNew bool
}

// contentUnits splits a chat request into its system and message content
// units: a string content is one unit, an array content one unit per block.
// Both supported grammars share this shape.
func contentUnits(raw json.RawMessage) []contentUnit {
	var req struct {
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(raw, &req) != nil {
		return nil
	}
	var units []contentUnit
	add := func(role string, content json.RawMessage) {
		var text string
		if json.Unmarshal(content, &text) == nil {
			units = append(units, contentUnit{key: unitKey(role, content), role: role, text: text})
			return
		}
		var blocks []json.RawMessage
		if json.Unmarshal(content, &blocks) != nil {
			return
		}
		for _, b := range blocks {
			units = append(units, contentUnit{key: unitKey(role, b), role: role, text: blockText(b)})
		}
	}
	if len(req.System) > 0 {
		add("system", req.System)
	}
	for _, m := range req.Messages {
		add(m.Role, m.Content)
	}
	return units
}

func blockText(raw json.RawMessage) string {
	var b struct {
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return ""
	}
	if len(b.Content) == 0 {
		return b.Text
	}
	var s string
	if json.Unmarshal(b.Content, &s) == nil {
		return b.Text + s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(b.Content, &parts)
	out := b.Text
	for _, p := range parts {
		out += p.Text
	}
	return out
}

func unitKey(role string, content json.RawMessage) string {
	var v any
	if json.Unmarshal(content, &v) == nil {
		// Cache markers are not content.
		if m, ok := v.(map[string]any); ok {
			delete(m, "cache_control")
		}
		content, _ = json.Marshal(v)
	}
	sum := sha256.Sum256(append([]byte(role+"\x00"), content...))
	return hex.EncodeToString(sum[:])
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
