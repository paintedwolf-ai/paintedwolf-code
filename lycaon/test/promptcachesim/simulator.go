package promptcachesim

import (
	"errors"
	"fmt"
	"time"
)

// ErrWireViolation is returned when a parsed wire request violates a blocking
// provider grammar or profile constraint (e.g. 5th marker, Nova TTL, thinking marker).
var ErrWireViolation = errors.New("wire grammar or cache constraint violation")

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

// Evict evicts all cached entries in namespace ns at the current clock time.
func (s *Simulator) Evict(ns Namespace) int {
	return s.store.Evict(ns, s.clock.Now())
}

// EvictReplica evicts all cached entries for replicaID at the current clock time.
func (s *Simulator) EvictReplica(replicaID string) int {
	return s.store.EvictReplica(replicaID, s.clock.Now())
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
// attribution, and all provenance metadata required by PC02.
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
	timing := req.Timing.Normalize(s.clock.Now())
	ns := req.Namespace
	if ns.Model == "" {
		ns.Model = req.Parsed.Model
	}
	if ns.ControlsDigest == "" {
		ns.ControlsDigest = req.Parsed.ControlsDigest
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
		s.simulateAutomaticPrefix(res, ns, req.Profile, req.Parsed, cumTokens, cumDigests, timing)
	case LookupLocalKV:
		s.simulateLocalKV(res, ns, req.Profile, req.Parsed, cumTokens, cumDigests, timing)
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
