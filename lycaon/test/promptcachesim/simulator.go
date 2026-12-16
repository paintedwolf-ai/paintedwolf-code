package promptcachesim

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrWireViolation is returned when a parsed wire request violates a blocking
	// provider grammar or profile constraint (e.g. 5th marker, Nova TTL, thinking marker).
	ErrWireViolation = errors.New("wire grammar or cache constraint violation")
	// ErrInvalidTiming is returned when a request's timing schedule is non-monotonic
	// (e.g. Access < Start, Publish < Start, or Complete < Publish).
	ErrInvalidTiming = errors.New("invalid non-monotonic request timing")
	// ErrNamespaceConflict is returned when caller-supplied Namespace.Model or
	// Namespace.ControlsDigest conflicts with the parsed wire request identity.
	ErrNamespaceConflict = errors.New("namespace conflicts with wire request identity")
)

// Simulator evaluates parsed wire requests against a provider cache Store and
// an injected Clock.
type Simulator struct {
	clock Clock
	store *Store
}

// NewSimulator creates a Simulator using clock (defaults to UTC epoch if nil).
func NewSimulator(clock Clock) *Simulator {
	if clock == nil {
		clock = NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	}
	return &Simulator{
		clock: clock,
		store: NewStore(),
	}
}

// Store returns the underlying provider cache store for inspection or eviction.
func (s *Simulator) Store() *Store { return s.store }

// Evict evicts already-resident entries in namespace ns at the current clock time.
func (s *Simulator) Evict(ns Namespace) int {
	return s.store.EvictAt(s.clock.Now(), ns)
}

// EvictAt evicts already-resident entries (PublishedAt <= at) matching ns at event time at.
func (s *Simulator) EvictAt(at time.Time, ns Namespace) int {
	return s.store.EvictAt(at, ns)
}

// EvictInFlightAt invalidates matching entries including future in-flight publications.
func (s *Simulator) EvictInFlightAt(at time.Time, ns Namespace) int {
	return s.store.EvictInFlightAt(at, ns)
}

// EvictReplica evicts already-resident entries for replicaID at the current clock time.
func (s *Simulator) EvictReplica(replicaID string) int {
	return s.store.EvictReplicaAt(s.clock.Now(), replicaID)
}

// EvictReplicaAt evicts already-resident entries for replicaID at event time at.
func (s *Simulator) EvictReplicaAt(at time.Time, replicaID string) int {
	return s.store.EvictReplicaAt(at, replicaID)
}

// SimRequest bundles one parsed wire request with its namespace, profile,
// counter, and lifecycle timing.
type SimRequest struct {
	Namespace Namespace
	Profile   ResolvedProfile
	Counter   UnitCounter
	Parsed    *ParsedRequest
	Timing    RequestTiming
	IsRefresh bool
}

// SimResult reports disjoint billing bins, exact rational cost, interval
// attribution, and the provenance metadata that makes each figure traceable.
type SimResult struct {
	Namespace           Namespace
	RouteProfile        string
	Model               string
	CounterIdentity     string
	CounterUnit         string
	PriceSchedule       PriceSchedule
	ResidencyAssumption string
	Bins                BillingBins
	Cost                CostReport
	Intervals           []IntervalRecord
	Rejected            bool
	Violations          []WireViolation
	IsRefresh           bool
}

// Simulate executes one request against the provider cache model.
func (s *Simulator) Simulate(req SimRequest) (*SimResult, error) {
	if req.Parsed == nil {
		return nil, fmt.Errorf("promptcachesim: ParsedRequest is nil")
	}
	timing, err := validateAndNormalizeTiming(req.Timing, s.clock.Now())
	if err != nil {
		return nil, err
	}
	ns, err := resolveAndVerifyNamespace(req.Namespace, req.Parsed, req.Profile)
	if err != nil {
		return nil, err
	}

	res := &SimResult{
		Namespace:       ns,
		RouteProfile:    req.Profile.RouteProfile,
		Model:           ns.Model,
		CounterIdentity: req.Counter.Identity,
		CounterUnit:     req.Counter.Unit,
		PriceSchedule:   req.Profile.PriceSchedule,
		Violations:      append([]WireViolation(nil), req.Parsed.Violations...),
		IsRefresh:       req.IsRefresh,
	}
	if req.Profile.Residency != nil {
		res.ResidencyAssumption = req.Profile.Residency.Name
	}
	if req.Parsed.HasBlockingViolation() {
		res.Rejected = true
		return res, ErrWireViolation
	}

	cumTokens, cumDigests := computeCumulativePrefix(req.Parsed.Positions)

	switch req.Profile.Lookup {
	case LookupExplicitLookback, LookupExplicitExact:
		s.simulateExplicit(res, ns, req.Profile, req.Parsed, cumTokens, cumDigests, timing)
	case LookupAutomaticPrefix:
		s.simulateAutomaticPrefix(res, ns, req.Profile, req.Counter, req.Parsed, cumTokens, cumDigests, timing)
	case LookupLocalKV:
		s.simulateLocalKV(res, ns, req.Profile, req.Counter, req.Parsed, cumTokens, cumDigests, timing)
	default:
		s.simulateNone(res, req.Parsed)
	}

	cost, err := ComputeCost(res.Bins, req.Profile.PriceSchedule)
	if err != nil {
		return res, err
	}
	res.Cost = cost
	return res, nil
}

func validateAndNormalizeTiming(t RequestTiming, fallback time.Time) (RequestTiming, error) {
	norm := t.Normalize(fallback)
	if norm.Access.Before(norm.Start) {
		return RequestTiming{}, fmt.Errorf("%w: access (%s) precedes start (%s)", ErrInvalidTiming, norm.Access, norm.Start)
	}
	if norm.Publish.Before(norm.Start) {
		return RequestTiming{}, fmt.Errorf("%w: publish (%s) precedes start (%s)", ErrInvalidTiming, norm.Publish, norm.Start)
	}
	if norm.Complete.Before(norm.Publish) {
		return RequestTiming{}, fmt.Errorf("%w: complete (%s) precedes publish (%s)", ErrInvalidTiming, norm.Complete, norm.Publish)
	}
	return norm, nil
}

func resolveAndVerifyNamespace(ns Namespace, parsed *ParsedRequest, profile ResolvedProfile) (Namespace, error) {
	wireModel := parsed.Model
	if wireModel != "" {
		if ns.Model != "" && ns.Model != wireModel {
			return Namespace{}, fmt.Errorf("%w: namespace model %q != wire model %q", ErrNamespaceConflict, ns.Model, wireModel)
		}
		ns.Model = wireModel
	}
	effectiveControls := effectiveControlsDigest(parsed, profile)
	if effectiveControls != "" {
		if ns.ControlsDigest != "" && ns.ControlsDigest != effectiveControls {
			return Namespace{}, fmt.Errorf("%w: namespace controls_digest %q != wire controls_digest %q", ErrNamespaceConflict, ns.ControlsDigest, effectiveControls)
		}
		ns.ControlsDigest = effectiveControls
	}
	return ns, nil
}

func effectiveControlsDigest(parsed *ParsedRequest, profile ResolvedProfile) string {
	raw, _ := json.Marshal(struct {
		WireControls         string  `json:"wire_controls"`
		Grammar              Grammar `json:"grammar"`
		RouteProfile         string  `json:"route_profile"`
		PromptCacheKey       string  `json:"prompt_cache_key,omitempty"`
		PromptCacheRetention string  `json:"prompt_cache_retention,omitempty"`
		AffinityHeader       string  `json:"affinity_header,omitempty"`
		AffinityValue        string  `json:"affinity_value,omitempty"`
		KeepAlive            string  `json:"keep_alive,omitempty"`
	}{
		WireControls:         parsed.ControlsDigest,
		Grammar:              parsed.Grammar,
		RouteProfile:         profile.RouteProfile,
		PromptCacheKey:       parsed.PromptCacheKey,
		PromptCacheRetention: parsed.PromptCacheRetention,
		AffinityHeader:       parsed.AffinityHeader,
		AffinityValue:        parsed.AffinityValue,
		KeepAlive:            parsed.KeepAlive,
	})
	return sha256Hex(raw)
}

func (s *Simulator) simulateNone(res *SimResult, parsed *ParsedRequest) {
	res.Bins = BillingBins{TotalInput: parsed.TotalTokens, Uncached: parsed.TotalTokens}
	if parsed.TotalTokens > 0 {
		res.Intervals = append(res.Intervals, IntervalRecord{
			StartTokens:  0,
			EndTokens:    parsed.TotalTokens,
			Bin:          "uncached",
			PrimaryCause: CauseNoCacheSupport,
		})
	}
}

func computeCumulativePrefix(positions []WirePosition) ([]int, []string) {
	cumTokens := make([]int, len(positions))
	cumDigests := make([]string, len(positions))
	runningTokens := 0
	prevDigest := ""
	for i, pos := range positions {
		runningTokens += pos.Tokens
		cumTokens[i] = runningTokens
		prevDigest = sha256Hex([]byte(prevDigest + "|" + pos.ContentHash))
		cumDigests[i] = prevDigest
	}
	return cumTokens, cumDigests
}

func collectEffectiveMarkers(parsed *ParsedRequest) []WireMarker {
	out := make([]WireMarker, 0, len(parsed.Markers)+1)
	out = append(out, parsed.Markers...)
	if parsed.TopLevelMarker != nil && len(parsed.Positions) > 0 {
		m := *parsed.TopLevelMarker
		m.PositionIndex = len(parsed.Positions) - 1
		out = append(out, m)
	}
	return out
}
