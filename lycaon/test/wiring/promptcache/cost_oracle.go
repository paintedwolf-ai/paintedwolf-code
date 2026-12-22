package promptcache

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

// WorkloadStepSpec defines one independently derived reference step from the
// work script, allowance manifest, and calibrated cache simulator. Candidate
// serializers, candidate cause labels, candidate tariffs, and measured
// candidate lengths never supply these fields.
type WorkloadStepSpec struct {
	// LogicalID + AttemptIndex uniquely identify one physical HTTP attempt
	// (AttemptIndex defaults to 1 when 0), supporting parallel same-step workers
	// and out-of-order retry arrivals.
	LogicalID       string
	AttemptIndex    int
	StepIndex       int
	Checkpoint      string
	ProducerKind    modelcall.SessionProducerKind
	Route           string
	Model           string
	IsRetry         bool
	IsRefresh       bool
	IsIdleResume    bool
	IsRestartResume bool
	IsColdBoundary  bool

	ReferenceBins promptcachesim.BillingBins
	// PriceSchedule is the authoritative, independently declared route tariff.
	PriceSchedule promptcachesim.PriceSchedule

	MaxUncachedTokens int
	MaxWriteByTTL     map[time.Duration]int

	MinReadFloor           int
	EligibleStandingDemand int
	EligibleHistoryDemand  int
	RequiredTierHits       []string

	EligibleNewContentUnits int
	ExpectedGrammarOverhead int

	SessionUsableInput                    int
	ProviderUsableInputAfterOutputReserve int
	PayloadAllowance                      int
	InstructionAllowance                  int
	FramingAllowance                      int
	AuthorizedPriorPrefix                 int
}

// CandidateStepObservation captures one physical attempt observed from the
// candidate system under test (from the loopback wire capture).
type CandidateStepObservation struct {
	LogicalID    string
	AttemptIndex int
	StepIndex    int
	CallID       string
	ProducerKind modelcall.SessionProducerKind
	Route        string
	Model        string
	IsRetry      bool
	IsRefresh    bool
	UnknownUsage bool

	Bins promptcachesim.BillingBins
	// ReportedSchedule is an optional candidate-claimed tariff inspected solely
	// to detect tariff-downgrade tampering; candidate cost is ALWAYS computed
	// from the independently declared reference route schedule.
	ReportedSchedule *promptcachesim.PriceSchedule
	TierHits         map[string]bool

	WrittenEligibleContentUnits int
	GrammarOverheadUnits        int

	SerializedInputTokens  int
	PayloadTokens          int
	InstructionTokens      int
	FramingTokens          int
	MediaTokens            int
	LogicalToolResultBytes []int
	MaxToolResultBytes     int
	RefreshMaxTokens       int
}

// AccountingViolation pinpoints one failed invariant with cause, step, units,
// and violated allowance so overlapping causes are each reported independently.
type AccountingViolation struct {
	Invariant    string
	Cause        string
	StepIndex    int
	ProducerKind modelcall.SessionProducerKind
	Units        string
	Allowance    string
	Detail       string
}

func (v AccountingViolation) String() string {
	return fmt.Sprintf("[%s/%s] step=%d producer=%s units=%s allowance=%s: %s",
		v.Invariant, v.Cause, v.StepIndex, v.ProducerKind, v.Units, v.Allowance, v.Detail)
}

// CheckpointCostSummary records exact rational cumulative costs at one
// scripted work checkpoint.
type CheckpointCostSummary struct {
	Checkpoint     string
	StepIndex      int
	CandidateCost  promptcachesim.CostReport
	ReferenceCost  promptcachesim.CostReport
	WithinCeiling  bool
	UncertainCalls int
}

// PhysicalAmplificationReport tracks physical write amplification in content
// units separately from price and grammar/wrapper overhead.
type PhysicalAmplificationReport struct {
	WarmWrittenUnits    int
	WarmNewContentUnits int
	GrammarOverhead     int
	Ratio               *big.Rat // nil when WarmNewContentUnits == 0
	NotApplicable       bool
}

// ReadExpectationReport derives model-specific read floors from eligible
// fixture demand rather than any universal percentage.
type ReadExpectationReport struct {
	ObservedReads          int
	ReferenceReadFloor     int
	EligibleStandingDemand int
	EligibleHistoryDemand  int
	ExpectedRatio          *big.Rat
	ObservedRatio          *big.Rat
	NotApplicable          bool
}

// WorkloadCostReport is the complete independent oracle verdict for a cell.
type WorkloadCostReport struct {
	CellID            string
	CandidateTotal    promptcachesim.CostReport
	ReferenceTotal    promptcachesim.CostReport
	Checkpoints       []CheckpointCostSummary
	Amplification     PhysicalAmplificationReport
	ReadExpectation   ReadExpectationReport
	UncertainAttempts []CandidateStepObservation
	Violations        []AccountingViolation
}

// HasViolation reports whether any violation matches invariant and cause
// (empty string matches any value for that field).
func (r WorkloadCostReport) HasViolation(invariant, cause string) bool {
	for _, v := range r.Violations {
		if (invariant == "" || v.Invariant == invariant) && (cause == "" || v.Cause == cause) {
			return true
		}
	}
	return false
}

type attemptIdentity struct {
	logicalID    string
	attemptIndex int
}

func refIdentity(r WorkloadStepSpec) attemptIdentity {
	return attemptIdentity{
		logicalID:    strings.TrimSpace(r.LogicalID),
		attemptIndex: r.AttemptIndex,
	}
}

func candIdentity(c CandidateStepObservation) attemptIdentity {
	id := strings.TrimSpace(c.LogicalID)
	if id == "" {
		id = strings.TrimSpace(c.CallID)
	}
	return attemptIdentity{
		logicalID:    id,
		attemptIndex: c.AttemptIndex,
	}
}

// EvaluateWorkloadCost compares candidate observations against an independently
// constructed reference stream matched strictly by stable logical identity and
// physical attempt number. Candidate costs are ALWAYS priced from the
// independently declared reference route schedule, never from candidate tariffs.
func EvaluateWorkloadCost(cellID string, reference []WorkloadStepSpec, candidate []CandidateStepObservation) WorkloadCostReport {
	report := WorkloadCostReport{CellID: cellID}

	refByID := make(map[attemptIdentity]int, len(reference))
	routeTariffs := make(map[string]promptcachesim.PriceSchedule)
	for idx, ref := range reference {
		id := refIdentity(ref)
		if id.logicalID == "" {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "missing_logical_identity",
				StepIndex:    ref.StepIndex,
				ProducerKind: ref.ProducerKind,
				Units:        "empty",
				Allowance:    "non_empty_logical_id",
				Detail:       fmt.Sprintf("reference step %d (%s) missing LogicalID", ref.StepIndex, ref.ProducerKind),
			})
			continue
		}
		if id.attemptIndex <= 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "invalid_attempt_index",
				StepIndex:    ref.StepIndex,
				ProducerKind: ref.ProducerKind,
				Units:        fmt.Sprintf("%d", id.attemptIndex),
				Allowance:    ">=1",
				Detail:       fmt.Sprintf("reference step %d (%s) has invalid AttemptIndex %d", ref.StepIndex, id.logicalID, id.attemptIndex),
			})
			continue
		}
		if _, dup := refByID[id]; dup {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "duplicate_attempt_identity",
				StepIndex:    ref.StepIndex,
				ProducerKind: ref.ProducerKind,
				Units:        fmt.Sprintf("%s#%d", id.logicalID, id.attemptIndex),
				Allowance:    "unique_attempt_identity",
				Detail:       fmt.Sprintf("duplicate reference attempt identity (%s, attempt %d)", id.logicalID, id.attemptIndex),
			})
			continue
		}
		refByID[id] = idx
		if ref.Route != "" && !ref.PriceSchedule.Unpriced {
			if _, exists := routeTariffs[ref.Route]; !exists {
				routeTariffs[ref.Route] = ref.PriceSchedule
			}
		}
	}

	matchedCandByRef := make([]*CandidateStepObservation, len(reference))
	seenCandIDs := make(map[attemptIdentity]bool, len(candidate))
	var extraCands []CandidateStepObservation

	for i := range candidate {
		cand := &candidate[i]
		id := candIdentity(*cand)
		if id.logicalID == "" {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "missing_logical_identity",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        "empty",
				Allowance:    "non_empty_logical_id",
				Detail:       fmt.Sprintf("candidate observation at step %d (%s) missing LogicalID/CallID", cand.StepIndex, cand.ProducerKind),
			})
			extraCands = append(extraCands, *cand)
			continue
		}
		if id.attemptIndex <= 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "invalid_attempt_index",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d", id.attemptIndex),
				Allowance:    ">=1",
				Detail:       fmt.Sprintf("candidate observation (%s) at step %d has missing/invalid AttemptIndex %d", id.logicalID, cand.StepIndex, id.attemptIndex),
			})
			extraCands = append(extraCands, *cand)
			continue
		}
		if seenCandIDs[id] {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "duplicate_attempt_identity",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%s#%d", id.logicalID, id.attemptIndex),
				Allowance:    "unique_attempt_identity",
				Detail:       fmt.Sprintf("duplicate candidate attempt identity (%s, attempt %d)", id.logicalID, id.attemptIndex),
			})
			extraCands = append(extraCands, *cand)
			continue
		}
		seenCandIDs[id] = true

		refIdx, ok := refByID[id]
		if !ok {
			extraCands = append(extraCands, *cand)
			continue
		}
		matchedCandByRef[refIdx] = cand
	}

	var refCostReports []promptcachesim.CostReport
	var candCostReports []promptcachesim.CostReport
	multiRouteUSD := usesMultiRoutePricing(reference)

	for idx, ref := range reference {
		refCost, err := promptcachesim.ComputeCost(ref.ReferenceBins, ref.PriceSchedule)
		if err != nil {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "billing_conservation_violated",
				StepIndex:    ref.StepIndex,
				ProducerKind: ref.ProducerKind,
				Units:        fmt.Sprintf("%d", ref.ReferenceBins.TotalInput),
				Allowance:    "exact_conservation",
				Detail:       "reference " + err.Error(),
			})
		}
		refCostReports = append(refCostReports, refCost)

		cand := matchedCandByRef[idx]
		if cand == nil {
			id := refIdentity(ref)
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "missing_expected_call",
				StepIndex:    ref.StepIndex,
				ProducerKind: ref.ProducerKind,
				Units:        "0",
				Allowance:    fmt.Sprintf("%s#%d", id.logicalID, id.attemptIndex),
				Detail:       fmt.Sprintf("scripted %s call (%s attempt %d) at step %d was not observed", ref.ProducerKind, id.logicalID, id.attemptIndex, ref.StepIndex),
			})
			continue
		}

		// Verify producer, step, retry, route, and model integrity on the matched identity.
		if ref.ProducerKind != "" && cand.ProducerKind != ref.ProducerKind {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "producer_mismatch",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        string(cand.ProducerKind),
				Allowance:    string(ref.ProducerKind),
				Detail:       fmt.Sprintf("logical %q attempt %d changed producer from %s to %s", ref.LogicalID, ref.AttemptIndex, ref.ProducerKind, cand.ProducerKind),
			})
		}
		if ref.StepIndex > 0 && cand.StepIndex != ref.StepIndex {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "step_mismatch",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("step=%d", cand.StepIndex),
				Allowance:    fmt.Sprintf("step=%d", ref.StepIndex),
				Detail:       fmt.Sprintf("logical %q attempt %d observed at step %d, declared step %d", ref.LogicalID, ref.AttemptIndex, cand.StepIndex, ref.StepIndex),
			})
		}
		if cand.IsRetry != ref.IsRetry {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "retry_mismatch",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("is_retry=%v", cand.IsRetry),
				Allowance:    fmt.Sprintf("is_retry=%v", ref.IsRetry),
				Detail:       fmt.Sprintf("logical %q attempt %d observed is_retry=%v, declared is_retry=%v", ref.LogicalID, ref.AttemptIndex, cand.IsRetry, ref.IsRetry),
			})
		}
		if ref.Route != "" && cand.Route != ref.Route {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "route_substitution",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        cand.Route,
				Allowance:    ref.Route,
				Detail:       fmt.Sprintf("logical %q attempt %d substituted route %q for declared %q", ref.LogicalID, ref.AttemptIndex, cand.Route, ref.Route),
			})
		}
		if ref.Model != "" && strings.TrimSpace(cand.Model) != ref.Model {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "route_substitution",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        cand.Model,
				Allowance:    ref.Model,
				Detail:       fmt.Sprintf("logical %q attempt %d observed model %q for declared %q", ref.LogicalID, ref.AttemptIndex, cand.Model, ref.Model),
			})
		}

		// Reject any cheaper candidate-claimed tariff even when bins are identical.
		if cand.ReportedSchedule != nil {
			checkCandidateTariffTampering(&report, ref, *cand)
		}

		if cand.UnknownUsage {
			report.UncertainAttempts = append(report.UncertainAttempts, *cand)
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "unknown_usage_unaccounted",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        "unknown",
				Allowance:    "known_usage",
				Detail:       fmt.Sprintf("attempt %q returned unknown usage; retained as uncertain charge", cand.CallID),
			})
		}

		// ALWAYS price candidate bins using the independently declared reference
		// route schedule — never cand.ReportedSchedule.
		candCost, err := promptcachesim.ComputeCost(cand.Bins, ref.PriceSchedule)
		if err != nil {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "billing_conservation_violated",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d", cand.Bins.TotalInput),
				Allowance:    "exact_conservation",
				Detail:       "candidate " + err.Error(),
			})
		}
		candCostReports = append(candCostReports, candCost)

		// I10: per-step uncached, write-by-TTL, and step cost gates.
		if cand.Bins.Uncached > ref.MaxUncachedTokens {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "uncached_surplus",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d", cand.Bins.Uncached),
				Allowance:    fmt.Sprintf("%d", ref.MaxUncachedTokens),
				Detail:       fmt.Sprintf("uncached tokens %d exceeded allowance %d (+%d surplus)", cand.Bins.Uncached, ref.MaxUncachedTokens, cand.Bins.Uncached-ref.MaxUncachedTokens),
			})
		}
		checkWriteTTLs(&report, ref, *cand)
		if !refCost.Unpriced && !candCost.Unpriced {
			if compareCost(candCost, refCost, multiRouteUSD) > 0 {
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I10",
					Cause:        "step_cost_exceeded",
					StepIndex:    cand.StepIndex,
					ProducerKind: cand.ProducerKind,
					Units:        formatCostValue(candCost, multiRouteUSD),
					Allowance:    formatCostValue(refCost, multiRouteUSD),
					Detail:       fmt.Sprintf("step input cost %s exceeded reference ceiling %s", formatCostValue(candCost, multiRouteUSD), formatCostValue(refCost, multiRouteUSD)),
				})
			}
		}

		// I11: physical amplification in content units (separate from price and grammar overhead).
		report.Amplification.GrammarOverhead += cand.GrammarOverheadUnits
		if !ref.IsColdBoundary && !ref.IsRestartResume && !ref.IsRefresh {
			report.Amplification.WarmWrittenUnits += cand.WrittenEligibleContentUnits
			report.Amplification.WarmNewContentUnits += ref.EligibleNewContentUnits
			if ref.EligibleNewContentUnits == 0 && cand.WrittenEligibleContentUnits > 0 {
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I11",
					Cause:        "zero_new_content_write",
					StepIndex:    cand.StepIndex,
					ProducerKind: cand.ProducerKind,
					Units:        fmt.Sprintf("%d", cand.WrittenEligibleContentUnits),
					Allowance:    "0",
					Detail:       fmt.Sprintf("wrote %d eligible content units with 0 new eligible content", cand.WrittenEligibleContentUnits),
				})
			} else if ref.EligibleNewContentUnits > 0 && cand.WrittenEligibleContentUnits > ref.EligibleNewContentUnits {
				ratio := big.NewRat(int64(cand.WrittenEligibleContentUnits), int64(ref.EligibleNewContentUnits))
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I11",
					Cause:        "physical_amplification_exceeded",
					StepIndex:    cand.StepIndex,
					ProducerKind: cand.ProducerKind,
					Units:        fmt.Sprintf("%d (%s)", cand.WrittenEligibleContentUnits, ratio.FloatString(3)),
					Allowance:    fmt.Sprintf("%d (1.000)", ref.EligibleNewContentUnits),
					Detail:       fmt.Sprintf("physical write amplification %s exceeds 1.000 (grammar overhead=%d reported separately)", ratio.FloatString(3), cand.GrammarOverheadUnits),
				})
			}
		}

		// I12: model-specific read floors derived from eligible fixture demand + per-step tier hits.
		eligibleDemand := ref.EligibleStandingDemand + ref.EligibleHistoryDemand
		if eligibleDemand > 0 {
			report.ReadExpectation.EligibleStandingDemand += ref.EligibleStandingDemand
			report.ReadExpectation.EligibleHistoryDemand += ref.EligibleHistoryDemand
			report.ReadExpectation.ReferenceReadFloor += ref.MinReadFloor
			report.ReadExpectation.ObservedReads += cand.Bins.Read
			if cand.Bins.Read < ref.MinReadFloor {
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I12",
					Cause:        "read_floor_missed",
					StepIndex:    cand.StepIndex,
					ProducerKind: cand.ProducerKind,
					Units:        fmt.Sprintf("%d", cand.Bins.Read),
					Allowance:    fmt.Sprintf("%d", ref.MinReadFloor),
					Detail:       fmt.Sprintf("cache reads %d below eligible fixture read floor %d (demand=%d)", cand.Bins.Read, ref.MinReadFloor, eligibleDemand),
				})
			}
			for _, tier := range ref.RequiredTierHits {
				if !cand.TierHits[tier] {
					report.Violations = append(report.Violations, AccountingViolation{
						Invariant:    "I12",
						Cause:        "missing_tier_hit",
						StepIndex:    cand.StepIndex,
						ProducerKind: cand.ProducerKind,
						Units:        "0",
						Allowance:    "1",
						Detail:       fmt.Sprintf("missing required %q cache tier hit (overall read percentage cannot waive a tier miss)", tier),
					})
				}
			}
		}

		// I16: per-request serialized input, background allowances, refresh bounds, and tool-result caps.
		checkRequestSizeBounds(&report, ref, *cand)

		// Checkpoint cumulative cost gate.
		if ref.Checkpoint != "" {
			refCum := promptcachesim.SumCosts(refCostReports...)
			candCum := promptcachesim.SumCosts(candCostReports...)
			within := true
			if !refCum.Unpriced && !candCum.Unpriced && compareCost(candCum, refCum, multiRouteUSD) > 0 {
				within = false
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I18",
					Cause:        "cumulative_cost_exceeded",
					StepIndex:    ref.StepIndex,
					ProducerKind: ref.ProducerKind,
					Units:        formatCostValue(candCum, multiRouteUSD),
					Allowance:    formatCostValue(refCum, multiRouteUSD),
					Detail:       fmt.Sprintf("checkpoint %q cumulative cost %s exceeded reference ceiling %s", ref.Checkpoint, formatCostValue(candCum, multiRouteUSD), formatCostValue(refCum, multiRouteUSD)),
				})
			}
			report.Checkpoints = append(report.Checkpoints, CheckpointCostSummary{
				Checkpoint:     ref.Checkpoint,
				StepIndex:      ref.StepIndex,
				CandidateCost:  candCum,
				ReferenceCost:  refCum,
				WithinCeiling:  within,
				UncertainCalls: len(report.UncertainAttempts),
			})
		}
	}

	// Any extra/unclassified candidate call fails I18 by its own accounting check
	// and is priced strictly from the independently declared route tariff.
	defaultSched := firstPricedSchedule(reference)
	for _, extra := range extraCands {
		extraSched := defaultSched
		if s, ok := routeTariffs[extra.Route]; ok {
			extraSched = s
		}
		extraCost, err := promptcachesim.ComputeCost(extra.Bins, extraSched)
		if err == nil {
			candCostReports = append(candCostReports, extraCost)
		}
		if extra.UnknownUsage {
			report.UncertainAttempts = append(report.UncertainAttempts, extra)
		}
		id := candIdentity(extra)
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I18",
			Cause:        "extra_auxiliary_call",
			StepIndex:    extra.StepIndex,
			ProducerKind: extra.ProducerKind,
			Units:        fmt.Sprintf("%d", extra.Bins.TotalInput),
			Allowance:    "0",
			Detail:       fmt.Sprintf("unnecessary/undeclared %s call (%s#%d) at step %d (cost=%s)", extra.ProducerKind, id.logicalID, id.attemptIndex, extra.StepIndex, formatCostValue(extraCost, multiRouteUSD)),
		})
	}

	report.ReferenceTotal = promptcachesim.SumCosts(refCostReports...)
	report.CandidateTotal = promptcachesim.SumCosts(candCostReports...)

	// Final cumulative equivalent-work cost gate (I18).
	if !report.ReferenceTotal.Unpriced && !report.CandidateTotal.Unpriced {
		if compareCost(report.CandidateTotal, report.ReferenceTotal, multiRouteUSD) > 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I18",
				Cause:        "cumulative_cost_exceeded",
				StepIndex:    lastStepIndex(reference, candidate),
				ProducerKind: modelcall.ProducerCoordinator,
				Units:        formatCostValue(report.CandidateTotal, multiRouteUSD),
				Allowance:    formatCostValue(report.ReferenceTotal, multiRouteUSD),
				Detail:       fmt.Sprintf("total workload input cost %s exceeded reference ceiling %s", formatCostValue(report.CandidateTotal, multiRouteUSD), formatCostValue(report.ReferenceTotal, multiRouteUSD)),
			})
		}
	}

	// Finalize amplification and read expectation summaries.
	if report.Amplification.WarmNewContentUnits == 0 {
		report.Amplification.NotApplicable = true
	} else {
		report.Amplification.Ratio = big.NewRat(int64(report.Amplification.WarmWrittenUnits), int64(report.Amplification.WarmNewContentUnits))
	}
	totalEligibleDemand := report.ReadExpectation.EligibleStandingDemand + report.ReadExpectation.EligibleHistoryDemand
	if totalEligibleDemand == 0 {
		report.ReadExpectation.NotApplicable = true
	} else {
		report.ReadExpectation.ExpectedRatio = big.NewRat(int64(report.ReadExpectation.ReferenceReadFloor), int64(totalEligibleDemand))
		report.ReadExpectation.ObservedRatio = big.NewRat(int64(report.ReadExpectation.ObservedReads), int64(totalEligibleDemand))
	}

	return report
}

// checkCandidateTariffTampering rejects any candidate-claimed PriceSchedule that
// underprices relative to the independently declared reference route schedule.
func checkCandidateTariffTampering(report *WorkloadCostReport, ref WorkloadStepSpec, cand CandidateStepObservation) {
	claimed := *cand.ReportedSchedule
	auth := ref.PriceSchedule
	if auth.Unpriced {
		return
	}
	if claimed.Unpriced {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I10",
			Cause:        "tariff_downgrade_rejected",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        "unpriced",
			Allowance:    auth.Name,
			Detail:       fmt.Sprintf("candidate claimed unpriced tariff for priced route %q", ref.Route),
		})
		return
	}
	if auth.BaseInputPer1K != nil && (claimed.BaseInputPer1K == nil || claimed.BaseInputPer1K.Cmp(auth.BaseInputPer1K) < 0) {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I10",
			Cause:        "tariff_downgrade_rejected",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("%v", claimed.BaseInputPer1K),
			Allowance:    auth.BaseInputPer1K.RatString(),
			Detail:       "candidate claimed cheaper base_input_per_1k than declared route tariff",
		})
	}
	if auth.ReadMultiplier != nil && (claimed.ReadMultiplier == nil || claimed.ReadMultiplier.Cmp(auth.ReadMultiplier) < 0) {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I10",
			Cause:        "tariff_downgrade_rejected",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("%v", claimed.ReadMultiplier),
			Allowance:    auth.ReadMultiplier.RatString(),
			Detail:       "candidate claimed cheaper cache read multiplier than declared route tariff",
		})
	}
	for ttl, authMult := range auth.WriteMultipliers {
		if authMult == nil {
			continue
		}
		claimedMult := claimed.WriteMultipliers[ttl]
		if claimedMult == nil || claimedMult.Cmp(authMult) < 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "tariff_downgrade_rejected",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%v@%s", claimedMult, ttl),
				Allowance:    fmt.Sprintf("%s@%s", authMult.RatString(), ttl),
				Detail:       fmt.Sprintf("candidate claimed cheaper %s write multiplier than declared route tariff", ttl),
			})
		}
	}
}

func firstPricedSchedule(ref []WorkloadStepSpec) promptcachesim.PriceSchedule {
	for _, r := range ref {
		if !r.PriceSchedule.Unpriced {
			return r.PriceSchedule
		}
	}
	return promptcachesim.UnpricedSchedule("no_declared_route_tariff")
}

func checkWriteTTLs(report *WorkloadCostReport, ref WorkloadStepSpec, cand CandidateStepObservation) {
	ttls := make([]time.Duration, 0, len(cand.Bins.WriteByTTL))
	for ttl := range cand.Bins.WriteByTTL {
		ttls = append(ttls, ttl)
	}
	sort.Slice(ttls, func(i, j int) bool { return ttls[i] < ttls[j] })
	for _, ttl := range ttls {
		written := cand.Bins.WriteByTTL[ttl]
		if written <= 0 {
			continue
		}
		allowed := 0
		if ref.MaxWriteByTTL != nil {
			allowed = ref.MaxWriteByTTL[ttl]
		}
		if allowed == 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "write_ttl_mismatch",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d@%s", written, ttl),
				Allowance:    fmt.Sprintf("0@%s", ttl),
				Detail:       fmt.Sprintf("unexpected %s cache write of %d tokens where 0 was authorized", ttl, written),
			})
		} else if written > allowed {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I10",
				Cause:        "write_ttl_exceeded",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d@%s", written, ttl),
				Allowance:    fmt.Sprintf("%d@%s", allowed, ttl),
				Detail:       fmt.Sprintf("%s cache write of %d tokens exceeded allowance %d", ttl, written, allowed),
			})
		}
	}
}

func checkRequestSizeBounds(report *WorkloadCostReport, ref WorkloadStepSpec, cand CandidateStepObservation) {
	effectiveUsable := minPositive(ref.SessionUsableInput, ref.ProviderUsableInputAfterOutputReserve)
	if effectiveUsable > 0 && cand.SerializedInputTokens > effectiveUsable {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I16",
			Cause:        "request_input_exceeded",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("%d", cand.SerializedInputTokens),
			Allowance:    fmt.Sprintf("%d", effectiveUsable),
			Detail:       fmt.Sprintf("final serialized input %d (framing=%d media=%d) exceeded min(session=%d, provider=%d)", cand.SerializedInputTokens, cand.FramingTokens, cand.MediaTokens, ref.SessionUsableInput, ref.ProviderUsableInputAfterOutputReserve),
		})
	}
	if ref.PayloadAllowance > 0 && cand.PayloadTokens > ref.PayloadAllowance {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I16",
			Cause:        "background_allowance_exceeded",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("payload=%d", cand.PayloadTokens),
			Allowance:    fmt.Sprintf("payload=%d", ref.PayloadAllowance),
			Detail:       fmt.Sprintf("background payload %d exceeded declared allowance %d", cand.PayloadTokens, ref.PayloadAllowance),
		})
	}
	if ref.InstructionAllowance > 0 && cand.InstructionTokens > ref.InstructionAllowance {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I16",
			Cause:        "background_allowance_exceeded",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("instruction=%d", cand.InstructionTokens),
			Allowance:    fmt.Sprintf("instruction=%d", ref.InstructionAllowance),
			Detail:       fmt.Sprintf("background instruction %d exceeded declared allowance %d", cand.InstructionTokens, ref.InstructionAllowance),
		})
	}
	if ref.FramingAllowance > 0 && cand.FramingTokens > ref.FramingAllowance {
		report.Violations = append(report.Violations, AccountingViolation{
			Invariant:    "I16",
			Cause:        "background_allowance_exceeded",
			StepIndex:    cand.StepIndex,
			ProducerKind: cand.ProducerKind,
			Units:        fmt.Sprintf("framing=%d", cand.FramingTokens),
			Allowance:    fmt.Sprintf("framing=%d", ref.FramingAllowance),
			Detail:       fmt.Sprintf("envelope framing %d exceeded declared allowance %d", cand.FramingTokens, ref.FramingAllowance),
		})
	}
	if ref.IsRefresh {
		maxRefresh := ref.AuthorizedPriorPrefix + ref.FramingAllowance
		if maxRefresh > 0 && cand.SerializedInputTokens > maxRefresh {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I16",
				Cause:        "refresh_bound_exceeded",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("%d", cand.SerializedInputTokens),
				Allowance:    fmt.Sprintf("%d", maxRefresh),
				Detail:       fmt.Sprintf("refresh input %d exceeded authorized prior prefix (%d) + framing (%d)", cand.SerializedInputTokens, ref.AuthorizedPriorPrefix, ref.FramingAllowance),
			})
		}
		if cand.RefreshMaxTokens != 0 {
			report.Violations = append(report.Violations, AccountingViolation{
				Invariant:    "I16",
				Cause:        "refresh_bound_exceeded",
				StepIndex:    cand.StepIndex,
				ProducerKind: cand.ProducerKind,
				Units:        fmt.Sprintf("max_tokens=%d", cand.RefreshMaxTokens),
				Allowance:    "max_tokens=0",
				Detail:       fmt.Sprintf("refresh request must set max_tokens=0, got %d", cand.RefreshMaxTokens),
			})
		}
	}
	if cand.MaxToolResultBytes > 0 {
		for idx, sz := range cand.LogicalToolResultBytes {
			if sz > cand.MaxToolResultBytes {
				report.Violations = append(report.Violations, AccountingViolation{
					Invariant:    "I17",
					Cause:        "tool_result_limit_exceeded",
					StepIndex:    cand.StepIndex,
					ProducerKind: cand.ProducerKind,
					Units:        fmt.Sprintf("%d", sz),
					Allowance:    fmt.Sprintf("%d", cand.MaxToolResultBytes),
					Detail:       fmt.Sprintf("logical tool result[%d] is %d decoded UTF-8 bytes, exceeding derived ceiling %d", idx, sz, cand.MaxToolResultBytes),
				})
			}
		}
	}
}

// RefreshEconomicsReport compares refresh-plus-resume against a same-work
// no-refresh reference (Decision 004 / I17).
type RefreshEconomicsReport struct {
	RefreshPlusResumeCost promptcachesim.CostReport
	NoRefreshResumeCost   promptcachesim.CostReport
	Savings               *big.Rat
	StrictlyFavorable     bool
}

// CompareRefreshVsNoRefresh computes exact rational refresh economics for an
// eligible long park with standing already warm.
func CompareRefreshVsNoRefresh(refreshPlusResume, noRefreshResume []promptcachesim.BillingBins, schedule promptcachesim.PriceSchedule) (RefreshEconomicsReport, error) {
	var refReports []promptcachesim.CostReport
	for _, b := range refreshPlusResume {
		c, err := promptcachesim.ComputeCost(b, schedule)
		if err != nil {
			return RefreshEconomicsReport{}, err
		}
		refReports = append(refReports, c)
	}
	var noRefReports []promptcachesim.CostReport
	for _, b := range noRefreshResume {
		c, err := promptcachesim.ComputeCost(b, schedule)
		if err != nil {
			return RefreshEconomicsReport{}, err
		}
		noRefReports = append(noRefReports, c)
	}
	withRefresh := promptcachesim.SumCosts(refReports...)
	withoutRefresh := promptcachesim.SumCosts(noRefReports...)
	if withRefresh.Unpriced || withoutRefresh.Unpriced {
		return RefreshEconomicsReport{
			RefreshPlusResumeCost: withRefresh,
			NoRefreshResumeCost:   withoutRefresh,
		}, nil
	}
	savings := new(big.Rat).Sub(withoutRefresh.BaseEquivalent, withRefresh.BaseEquivalent)
	return RefreshEconomicsReport{
		RefreshPlusResumeCost: withRefresh,
		NoRefreshResumeCost:   withoutRefresh,
		Savings:               savings,
		StrictlyFavorable:     savings.Sign() > 0,
	}, nil
}

// AggregateLogicalToolResultBytes sums decoded UTF-8 byte length across
// repeated adapter content blocks that belong to one logical tool result.
func AggregateLogicalToolResultBytes(blocks []string) (totalBytes int, validUTF8 bool) {
	validUTF8 = true
	for _, blk := range blocks {
		if !utf8.ValidString(blk) {
			validUTF8 = false
		}
		totalBytes += len(blk)
	}
	return totalBytes, validUTF8
}

// IndependentTariffRates holds published per-1K-token USD rates for independent
// reference charge verification without reusing production internal/cost helpers.
type IndependentTariffRates struct {
	UncachedInputPer1K *big.Rat
	Write5mPer1K       *big.Rat
	Write1hPer1K       *big.Rat
	CacheReadPer1K     *big.Rat
	OutputPer1K        *big.Rat
}

// ParseIndependentTariffRates parses exact decimal USD-per-1K rates into rationals.
func ParseIndependentTariffRates(uncached, write5m, write1h, cacheRead, output string) (IndependentTariffRates, error) {
	parse := func(name, s string) (*big.Rat, error) {
		r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
		if !ok || r.Sign() < 0 {
			return nil, fmt.Errorf("invalid tariff rate %s=%q", name, s)
		}
		return r, nil
	}
	rU, err := parse("uncached", uncached)
	if err != nil {
		return IndependentTariffRates{}, err
	}
	r5m, err := parse("write5m", write5m)
	if err != nil {
		return IndependentTariffRates{}, err
	}
	r1h, err := parse("write1h", write1h)
	if err != nil {
		return IndependentTariffRates{}, err
	}
	rR, err := parse("cacheRead", cacheRead)
	if err != nil {
		return IndependentTariffRates{}, err
	}
	rOut, err := parse("output", output)
	if err != nil {
		return IndependentTariffRates{}, err
	}
	return IndependentTariffRates{
		UncachedInputPer1K: rU,
		Write5mPer1K:       r5m,
		Write1hPer1K:       r1h,
		CacheReadPer1K:     rR,
		OutputPer1K:        rOut,
	}, nil
}

// IndependentReferenceChargeNanoUSD computes exact expected USD charge in
// nanoUSD (1e9 per USD, rounded half-up) directly from disjoint billing bins,
// output tokens, and published per-1K tariff rates without reusing internal/cost.
// Fails closed on unknown write TTLs, nil rates for any used bin, and int64 overflow.
func IndependentReferenceChargeNanoUSD(bins promptcachesim.BillingBins, outputTokens int, tariff IndependentTariffRates) (int64, error) {
	if err := bins.VerifyConservation(); err != nil {
		return 0, err
	}
	if outputTokens < 0 {
		return 0, fmt.Errorf("negative output tokens: %d", outputTokens)
	}
	for ttl, count := range bins.WriteByTTL {
		if count <= 0 {
			continue
		}
		if ttl != 5*time.Minute && ttl != time.Hour {
			return 0, fmt.Errorf("unknown cache write TTL %s (%d tokens)", ttl, count)
		}
	}
	// Sum token * per1KRate across all disjoint charge buckets (including
	// zero-output cache refreshes where outputTokens == 0). Explicit zero
	// rates (*big.Rat == 0) are allowed; nil rates on used bins fail closed.
	sumPer1K := new(big.Rat)
	addTerm := func(label string, tokens int, rate *big.Rat) error {
		if tokens == 0 {
			return nil
		}
		if rate == nil {
			return fmt.Errorf("missing/nil tariff rate for used %s bin (%d tokens)", label, tokens)
		}
		if rate.Sign() < 0 {
			return fmt.Errorf("negative tariff rate for %s bin: %s", label, rate.RatString())
		}
		sumPer1K.Add(sumPer1K, new(big.Rat).Mul(big.NewRat(int64(tokens), 1), rate))
		return nil
	}
	if err := addTerm("uncached", bins.Uncached, tariff.UncachedInputPer1K); err != nil {
		return 0, err
	}
	if err := addTerm("write_5m", bins.WriteByTTL[5*time.Minute], tariff.Write5mPer1K); err != nil {
		return 0, err
	}
	if err := addTerm("write_1h", bins.WriteByTTL[time.Hour], tariff.Write1hPer1K); err != nil {
		return 0, err
	}
	if err := addTerm("cache_read", bins.Read, tariff.CacheReadPer1K); err != nil {
		return 0, err
	}
	if err := addTerm("output", outputTokens, tariff.OutputPer1K); err != nil {
		return 0, err
	}

	// Convert (USD * 1000) to nanoUSD: multiply by 1_000_000 (since 1e9 / 1e3 = 1e6).
	nanoRat := new(big.Rat).Mul(sumPer1K, big.NewRat(1_000_000, 1))
	return roundRatHalfUpInt64(nanoRat)
}

func roundRatHalfUpInt64(r *big.Rat) (int64, error) {
	if r == nil || r.Sign() == 0 {
		return 0, nil
	}
	num := new(big.Int).Set(r.Num())
	den := new(big.Int).Set(r.Denom())
	half := new(big.Int).Rsh(den, 1)
	if num.Sign() >= 0 {
		num.Add(num, half)
	} else {
		num.Sub(num, half)
	}
	q := new(big.Int).Quo(num, den)
	if !q.IsInt64() {
		return 0, fmt.Errorf("nanoUSD charge overflows int64: %s", q.String())
	}
	return q.Int64(), nil
}

// LedgerCallReceipt mirrors one SQLite llm_calls row for independent parity checks.
type LedgerCallReceipt struct {
	ID                 string
	Caller             string
	Status             string
	PromptTokens       int
	CompletionTokens   int
	CacheReadTokens    int
	CacheWriteTokens   int
	CacheWrite1HTokens int
	EstimatedNanoUSD   int64
	Unpriced           int
	RateSnapshotJSON   string
}

// VerifyLedgerRowParity asserts exact token, RateSnapshot, and nanoUSD parity
// between one persisted SQLite llm_calls row and the independent reference
// calculation from captured wire bins + published tariff rates.
func VerifyLedgerRowParity(row LedgerCallReceipt, wireBins promptcachesim.BillingBins, outputTokens int, tariff IndependentTariffRates) error {
	if row.Status != "reported" || row.Unpriced != 0 {
		return fmt.Errorf("call %s: status=%q unpriced=%d want reported/0", row.ID, row.Status, row.Unpriced)
	}
	snap := strings.TrimSpace(row.RateSnapshotJSON)
	if snap == "" || snap == "{}" {
		return fmt.Errorf("call %s: missing persisted rate_snapshot (%q)", row.ID, row.RateSnapshotJSON)
	}
	if row.PromptTokens != wireBins.TotalInput ||
		row.CompletionTokens != outputTokens ||
		row.CacheReadTokens != wireBins.Read ||
		row.CacheWriteTokens != wireBins.TotalWrites() ||
		row.CacheWrite1HTokens != wireBins.WriteByTTL[time.Hour] {
		return fmt.Errorf("call %s: tokens=(prompt=%d comp=%d read=%d write=%d write1h=%d) != wire=(total=%d comp=%d read=%d write=%d write1h=%d)",
			row.ID, row.PromptTokens, row.CompletionTokens, row.CacheReadTokens, row.CacheWriteTokens, row.CacheWrite1HTokens,
			wireBins.TotalInput, outputTokens, wireBins.Read, wireBins.TotalWrites(), wireBins.WriteByTTL[time.Hour])
	}
	wantNano, err := IndependentReferenceChargeNanoUSD(wireBins, outputTokens, tariff)
	if err != nil {
		return fmt.Errorf("call %s: independent charge error: %w", row.ID, err)
	}
	if row.EstimatedNanoUSD != wantNano {
		return fmt.Errorf("call %s: llm_calls.estimated_nano_usd=%d != independent reference %d", row.ID, row.EstimatedNanoUSD, wantNano)
	}
	return nil
}

func usesMultiRoutePricing(ref []WorkloadStepSpec) bool {
	var first *big.Rat
	for _, r := range ref {
		if r.PriceSchedule.BaseInputPer1K == nil {
			continue
		}
		if first == nil {
			first = r.PriceSchedule.BaseInputPer1K
			continue
		}
		if first.Cmp(r.PriceSchedule.BaseInputPer1K) != 0 {
			return true
		}
	}
	return false
}

func compareCost(a, b promptcachesim.CostReport, useUSD bool) int {
	if useUSD && a.USD != nil && b.USD != nil {
		return a.USD.Cmp(b.USD)
	}
	if a.BaseEquivalent == nil || b.BaseEquivalent == nil {
		return 0
	}
	return a.BaseEquivalent.Cmp(b.BaseEquivalent)
}

func formatCostValue(c promptcachesim.CostReport, useUSD bool) string {
	if c.Unpriced {
		return "unpriced(" + c.UnpricedReason + ")"
	}
	if useUSD && c.USD != nil {
		return "$" + c.USD.FloatString(6)
	}
	if c.BaseEquivalent == nil {
		return "0"
	}
	if c.BaseEquivalent.IsInt() {
		return c.BaseEquivalent.Num().String() + " base_units"
	}
	return strings.TrimRight(strings.TrimRight(c.BaseEquivalent.FloatString(4), "0"), ".") + " base_units"
}

func minPositive(a, b int) int {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	default:
		return min(a, b)
	}
}

func lastStepIndex(ref []WorkloadStepSpec, cand []CandidateStepObservation) int {
	last := 0
	for _, r := range ref {
		if r.StepIndex > last {
			last = r.StepIndex
		}
	}
	for _, c := range cand {
		if c.StepIndex > last {
			last = c.StepIndex
		}
	}
	return last
}
