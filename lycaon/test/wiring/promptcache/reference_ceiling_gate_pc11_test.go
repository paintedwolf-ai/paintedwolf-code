package promptcache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

// PC11ReferenceCeilingViolation localizes one independent reference ceiling
// gate failure to exact cell, step, invariant, metric, observed/allowed values,
// and primary cause.
type PC11ReferenceCeilingViolation struct {
	CellID       string `json:"cell_id"`
	StepIndex    int    `json:"step_index"`
	Invariant    string `json:"invariant"`
	Metric       string `json:"metric"`
	Observed     string `json:"observed"`
	Allowed      string `json:"allowed"`
	PrimaryCause string `json:"primary_cause"`
	Detail       string `json:"detail"`
}

// PC11ReferenceCheckpointCost records observed vs allowed cumulative cost at
// one scripted workload checkpoint.
type PC11ReferenceCheckpointCost struct {
	Checkpoint    string                `json:"checkpoint"`
	StepIndex     int                   `json:"step_index"`
	CandidateCost *PairedReplayRational `json:"candidate_cost,omitempty"`
	ReferenceCost *PairedReplayRational `json:"reference_cost,omitempty"`
	WithinCeiling bool                  `json:"within_ceiling"`
}

// PC11ReferenceDerivationInputs records the static YAML, profile, and workload
// inputs used to drive the independent reference oracle (zero dependence on
// observed candidate usage or historical baseline cost).
type PC11ReferenceDerivationInputs struct {
	Workload                     string `json:"workload"`
	WindowMode                   string `json:"window_mode"`
	Route                        string `json:"route"`
	Model                        string `json:"model"`
	TariffName                   string `json:"tariff_name"`
	PhysicalWindowTokens         int    `json:"physical_window_tokens"`
	EffectiveLiveBudgetTokens    int    `json:"effective_live_budget_tokens"`
	MaxForegroundInputTokens     int    `json:"max_foreground_input_tokens"`
	PhysicalResidualTokens       int    `json:"physical_residual_tokens"`
	FramingAllowanceTokens       int    `json:"framing_allowance_tokens"`
	ScriptedStandingTokens       int    `json:"scripted_standing_tokens"`
	ScriptedStandingDriverTokens int    `json:"scripted_standing_driver_tokens"`
	ScriptedVolatileTailTokens   int    `json:"scripted_volatile_tail_tokens"`
	MaxLiveHistoryRows           int    `json:"max_live_history_rows"`
	MinEligiblePrefixTokens      int    `json:"min_eligible_prefix_tokens"`
	ExpectedCoordCalls           int    `json:"expected_coord_calls"`
	ExpectedWorkerCalls          int    `json:"expected_worker_calls"`
	ExpectedMinUtilityCalls      int    `json:"expected_min_utility_calls"`
}

// PC11ReferenceObserved summarizes simulator-replayed metrics for one cell.
type PC11ReferenceObserved struct {
	TotalCost                   *PairedReplayRational         `json:"total_cost,omitempty"`
	ReadRatio                   string                        `json:"read_ratio,omitempty"`
	ReadNotApplicable           bool                          `json:"read_not_applicable,omitempty"`
	WriteAmp                    string                        `json:"write_amp,omitempty"`
	WriteAmpNotApplicable       bool                          `json:"write_amp_not_applicable,omitempty"`
	Bins                        PairedReplayTokenBins         `json:"bins"`
	CheckpointCosts             []PC11ReferenceCheckpointCost `json:"checkpoint_costs"`
	StandingTierHits            int                           `json:"standing_tier_hits"`
	StandingTierRequired        int                           `json:"standing_tier_required"`
	HistoryTierHits             int                           `json:"history_tier_hits"`
	HistoryTierRequired         int                           `json:"history_tier_required"`
	VolatileTailViolations      int                           `json:"volatile_tail_violations"`
	ExchangesEvaluated          int                           `json:"exchanges_evaluated"`
	EligibleStandingDemandTotal int                           `json:"eligible_standing_demand_total"`
	EligibleHistoryDemandTotal  int                           `json:"eligible_history_demand_total"`
}

// PC11AuthorizedCutStep records one independently authorized history cut in the
// scripted workload plan (coordinator occurrence, physical dispatch step,
// trigger cause, dropped/replacement/retained row counts) for auditability.
type PC11AuthorizedCutStep struct {
	CoordOccurrence int    `json:"coord_occurrence"`
	PhysicalStep    int    `json:"physical_step"`
	Trigger         string `json:"trigger"`
	DroppedRows     int    `json:"dropped_rows"`
	ReplacementRows int    `json:"replacement_rows"`
	RetainedRows    int    `json:"retained_rows"`
}

// PC11ReferenceAllowed summarizes the independently derived ceilings, floors,
// and auditable cut schedule computed by EvaluateWorkloadCost for one cell.
type PC11ReferenceAllowed struct {
	TotalCeiling              *PairedReplayRational         `json:"total_ceiling,omitempty"`
	CheckpointCeilings        []PC11ReferenceCheckpointCost `json:"checkpoint_ceilings"`
	ReadFloorTokens           int                           `json:"read_floor_tokens"`
	ReadFloorRatio            string                        `json:"read_floor_ratio,omitempty"`
	MaxWriteAmpRatio          string                        `json:"max_write_amp_ratio"`
	MaxVolatileTailViolations int                           `json:"max_volatile_tail_violations"`
	MaxForegroundInputTokens  int                           `json:"max_foreground_input_tokens"`
	AuthorizedCutCount        int                           `json:"authorized_cut_count"`
	FirstAuthorizedCutStep    int                           `json:"first_authorized_cut_step"`
	AuthorizedCutSteps        []PC11AuthorizedCutStep       `json:"authorized_cut_steps,omitempty"`
	DerivationInputs          PC11ReferenceDerivationInputs `json:"derivation_inputs"`
}

// PC11ReferenceCeilingCellReport is one cell's independent reference ceiling
// qualification verdict.
type PC11ReferenceCeilingCellReport struct {
	CellID     string                          `json:"cell_id"`
	Workload   string                          `json:"workload"`
	WindowMode string                          `json:"window_mode"`
	Route      string                          `json:"route"`
	Model      string                          `json:"model"`
	Passed     bool                            `json:"passed"`
	Observed   PC11ReferenceObserved           `json:"observed"`
	Allowed    PC11ReferenceAllowed            `json:"allowed"`
	Violations []PC11ReferenceCeilingViolation `json:"violations"`
}

// PC11ReferenceCeilingReport is the top-level structured JSON artifact emitted
// to PW_REFERENCE_CEILING_REPORT_OUT.
type PC11ReferenceCeilingReport struct {
	EvidenceLabel     string                           `json:"evidence_label"`
	TariffLabel       string                           `json:"tariff_label"`
	CounterLabel      string                           `json:"counter_label"`
	CounterIdentity   string                           `json:"counter_identity"`
	PriceScheduleName string                           `json:"price_schedule_name"`
	CandidateDir      string                           `json:"candidate_dir"`
	ExpectedCells     int                              `json:"expected_cells"`
	EvaluatedCells    int                              `json:"evaluated_cells"`
	PassedCells       int                              `json:"passed_cells"`
	FailedCells       int                              `json:"failed_cells"`
	Cells             []PC11ReferenceCeilingCellReport `json:"cells"`
}

type pc11StreamResidency struct {
	standingResident  bool
	standingCapTokens int
	standingMinTokens int
	standingExpiresAt time.Time
	historyCapTokens  int
	historyMinTokens  int
	historyExpiresAt  time.Time
}

type pc11ReferenceTierBounds struct {
	streamKey                      string
	authorizedStandingTransition   bool
	minStandingNeed                int
	minHistoryNeed                 int
	expectedLeadingOmissionNotice  string
	authorizedStandingSystemHashes []string
}

func pc11AlignAutomaticRead(tokens, minEligible, blockSize int) int {
	if tokens < minEligible {
		return 0
	}
	if blockSize > 1 {
		return (tokens / blockSize) * blockSize
	}
	return tokens
}

// pc11AutomaticHistoryGuaranteesBlockCrossingExact reports whether adding
// historyTokens after an EXACT standingTokens length crosses at least one
// automatic-prefix block boundary strictly past standingTokens.
func pc11AutomaticHistoryGuaranteesBlockCrossingExact(standingTokens, historyTokens, minEligible, blockSize int) bool {
	if standingTokens <= 0 || historyTokens <= 0 {
		return false
	}
	alignedTotal := pc11AlignAutomaticRead(standingTokens+historyTokens, minEligible, blockSize)
	alignedStanding := pc11AlignAutomaticRead(standingTokens, minEligible, blockSize)
	return alignedTotal > alignedStanding && alignedTotal > standingTokens
}

// pc11AutomaticHistoryGuaranteesBlockCrossing reports whether historyMin is
// guaranteed to cross a block boundary strictly past standing across ALL
// possible standing residues when only a standing lower bound is known.
func pc11AutomaticHistoryGuaranteesBlockCrossing(standingMin, historyMin, minEligible, blockSize int) bool {
	if standingMin <= 0 || historyMin <= 0 {
		return false
	}
	if standingMin+historyMin < minEligible {
		return false
	}
	if blockSize > 1 {
		return historyMin >= blockSize
	}
	return true
}

func wireStandingSectionTokens(parsed *promptcachesim.ParsedRequest) int {
	if parsed == nil {
		return 0
	}
	total := 0
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools || pos.Section == promptcachesim.LocationSystem {
			total += pos.Tokens
			continue
		}
		break
	}
	return total
}

// pc11LeadingSystemHashes returns the ContentHash sequence of every leading
// LocationSystem position (skipping leading LocationTools, stopping at the
// first non-(Tools|System) position).
func pc11LeadingSystemHashes(parsed *promptcachesim.ParsedRequest) []string {
	if parsed == nil {
		return nil
	}
	var out []string
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools {
			continue
		}
		if pos.Section == promptcachesim.LocationSystem {
			out = append(out, pos.ContentHash)
			continue
		}
		break
	}
	return out
}

// pc11MatchedLeadingOmissionNoticeTokens returns the token count of the single
// additional trailing LocationSystem block ONLY when:
//  1. Both expectedNotice and authorizedStandingHashes are nonempty.
//  2. The leading LocationSystem sequence has exact length len(authorizedStandingHashes)+1
//     (proving no standing block was replaced or omitted).
//  3. Every prefix block [0..len(authorizedStandingHashes)-1] matches the
//     authorized standing ContentHash sequence in exact order (proving the full
//     authorized standing sequence remains intact).
//  4. The final additional block at index len(authorizedStandingHashes) matches
//     expectedNotice exactly.
//
// Any collision, replacement, mutation, or extra text fails closed (returns 0).
func pc11MatchedLeadingOmissionNoticeTokens(parsed *promptcachesim.ParsedRequest, expectedNotice string, authorizedStandingHashes []string) int {
	if parsed == nil || expectedNotice == "" || len(authorizedStandingHashes) == 0 {
		return 0
	}
	var sysPos []promptcachesim.WirePosition
	for _, pos := range parsed.Positions {
		if pos.Section == promptcachesim.LocationTools {
			continue
		}
		if pos.Section == promptcachesim.LocationSystem {
			sysPos = append(sysPos, pos)
			continue
		}
		break
	}
	if len(sysPos) != len(authorizedStandingHashes)+1 {
		return 0
	}
	for i, wantHash := range authorizedStandingHashes {
		if sysPos[i].ContentHash != wantHash {
			return 0
		}
	}
	extra := sysPos[len(authorizedStandingHashes)]
	if extra.RawText == expectedNotice {
		return extra.Tokens
	}
	return 0
}

func extractPC11TierHits(
	intervals []promptcachesim.IntervalRecord,
	parsed *promptcachesim.ParsedRequest,
	profile promptcachesim.ResolvedProfile,
	bounds pc11ReferenceTierBounds,
) map[string]bool {
	readPrefixEnd := 0
	for _, iv := range intervals {
		if iv.Bin == "read" && iv.StartTokens == readPrefixEnd && iv.EndTokens > readPrefixEnd {
			readPrefixEnd = iv.EndTokens
		}
	}
	wireStandingEnd := wireStandingSectionTokens(parsed)
	hits := make(map[string]bool, 2)

	if profile.Lookup == promptcachesim.LookupAutomaticPrefix {
		blockSize := 0
		if profile.Residency != nil {
			blockSize = profile.Residency.BlockSizeTokens
		}
		minEligible := profile.Bounds.MinEligible
		standingMin := pc11AlignAutomaticRead(bounds.minStandingNeed, minEligible, blockSize)
		standingSectionEnd := max(0, wireStandingEnd-pc11MatchedLeadingOmissionNoticeTokens(parsed, bounds.expectedLeadingOmissionNotice, bounds.authorizedStandingSystemHashes))
		wireStandingNeed := pc11AlignAutomaticRead(standingSectionEnd, minEligible, blockSize)
		if standingMin > 0 && readPrefixEnd >= standingMin && readPrefixEnd >= wireStandingNeed {
			hits["standing"] = true
		}
		// Keep the unmodified wireStandingEnd for actual history coverage so a read
		// ending within the leading system preamble never satisfies history.
		if readPrefixEnd > wireStandingEnd {
			expectedAligned := pc11AlignAutomaticRead(wireStandingEnd+bounds.minHistoryNeed, minEligible, blockSize)
			if bounds.minHistoryNeed == 0 || expectedAligned <= wireStandingEnd || readPrefixEnd >= expectedAligned {
				hits["history"] = true
			}
		}
		return hits
	}

	if bounds.minStandingNeed > 0 && readPrefixEnd >= bounds.minStandingNeed && readPrefixEnd >= wireStandingEnd {
		hits["standing"] = true
	}
	if bounds.minHistoryNeed > 0 && readPrefixEnd > wireStandingEnd && (readPrefixEnd-wireStandingEnd) >= bounds.minHistoryNeed {
		hits["history"] = true
	}
	return hits
}

// Cache residency follows the aligned schedule and the independent tariff.
func buildPC11ReferenceStepsFromPlan(
	plan pc11ScriptedWorkloadPlan,
	aligned []pc11AlignedStep,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
) ([]WorkloadStepSpec, map[string]pc11ReferenceTierBounds) {
	standingTTL := time.Duration(profile.Policy.Lifetime.Standing)
	historyTTL := time.Duration(profile.Policy.Lifetime.History)
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil {
		standingTTL = profile.Residency.ColdAfter
		historyTTL = profile.Residency.ColdAfter
	}
	minEligible := profile.Bounds.MinEligible
	blockSize := 0
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil {
		blockSize = profile.Residency.BlockSizeTokens
	}

	streams := make(map[string]*pc11StreamResidency)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	refSteps := make([]WorkloadStepSpec, 0, len(aligned))
	tierBoundsByLID := make(map[string]pc11ReferenceTierBounds, len(aligned))

	for i, item := range aligned {
		s := item.planStep
		if i > 0 {
			gap := s.stepGap
			if gap <= 0 {
				gap = 2 * time.Second
			}
			now = now.Add(gap)
		}

		st := streams[s.streamKey]
		if st == nil {
			st = &pc11StreamResidency{}
			streams[s.streamKey] = st
		}

		standingResident := !s.authorizedStandingTransition &&
			st.standingResident &&
			(st.standingExpiresAt.IsZero() || now.Before(st.standingExpiresAt))
		historyResident := standingResident && st.historyMinTokens > 0 && !s.authorizedCut &&
			(st.historyExpiresAt.IsZero() || now.Before(st.historyExpiresAt))

		eligibleStandingMin := 0
		eligibleStandingCap := 0
		eligibleHistoryMin := 0
		eligibleHistoryCap := 0
		var requiredTiers []string
		if standingResident && st.standingMinTokens >= minEligible {
			eligibleStandingMin = st.standingMinTokens
			eligibleStandingCap = st.standingCapTokens
			requiredTiers = append(requiredTiers, "standing")
		}
		if historyResident && eligibleStandingMin+st.historyMinTokens >= minEligible {
			eligibleHistoryMin = st.historyMinTokens
			eligibleHistoryCap = st.historyCapTokens
			if profile.Lookup != promptcachesim.LookupAutomaticPrefix ||
				pc11AutomaticHistoryGuaranteesBlockCrossing(eligibleStandingMin, st.historyMinTokens, minEligible, blockSize) {
				requiredTiers = append(requiredTiers, "history")
			}
		}

		authorizedWriteCap := s.newHistoryCapTokens
		nextHistCap := eligibleHistoryCap + s.newHistoryCapTokens
		nextHistMin := eligibleHistoryMin + s.minStableHistoryPerTurn
		if s.authorizedStandingTransition {
			authorizedWriteCap = st.historyCapTokens + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = st.historyMinTokens + s.minStableHistoryPerTurn
		} else if s.authorizedCut {
			authorizedWriteCap = s.retainedCapAfterCut + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = s.retainedMinAfterCut + s.minStableHistoryPerTurn
		} else if !historyResident && st.historyCapTokens > 0 {
			authorizedWriteCap = st.historyCapTokens + s.newHistoryCapTokens
			nextHistCap = authorizedWriteCap
			nextHistMin = st.historyMinTokens + s.minStableHistoryPerTurn
		}

		usableInput := plan.inputs.PhysicalResidualTokens
		if s.producer == modelcall.ProducerCoordinator || s.producer == modelcall.ProducerWorker {
			usableInput = plan.inputs.MaxForegroundInputTokens
		}

		spec := WorkloadStepSpec{
			LogicalID:                             item.logicalID,
			AttemptIndex:                          1,
			StepIndex:                             item.stepIndex,
			Checkpoint:                            s.checkpoint,
			ProducerKind:                          s.producer,
			Route:                                 item.route,
			Model:                                 item.model,
			IsColdBoundary:                        !standingResident,
			PriceSchedule:                         sched,
			EligibleStandingDemand:                eligibleStandingMin,
			EligibleHistoryDemand:                 eligibleHistoryMin,
			RequiredTierHits:                      requiredTiers,
			SessionUsableInput:                    usableInput,
			ProviderUsableInputAfterOutputReserve: usableInput,
		}

		populatePC11ReferenceStepBins(
			&spec, profile, s, standingResident,
			eligibleStandingCap, eligibleHistoryCap,
			eligibleStandingMin, eligibleHistoryMin,
			authorizedWriteCap, nextHistCap,
			minEligible, blockSize, standingTTL, historyTTL,
		)

		if s.minStableStandingTokens >= minEligible && s.standingWriteCapTokens > 0 {
			st.standingResident = true
			st.standingCapTokens = s.standingWriteCapTokens
			st.standingMinTokens = s.minStableStandingTokens
			if standingTTL > 0 {
				st.standingExpiresAt = now.Add(standingTTL)
			}
		}
		if nextHistMin > 0 && s.standingWriteCapTokens+nextHistCap >= minEligible {
			st.historyCapTokens = nextHistCap
			st.historyMinTokens = nextHistMin
			if historyTTL > 0 {
				st.historyExpiresAt = now.Add(historyTTL)
			}
		}

		refSteps = append(refSteps, spec)
		tierBoundsByLID[item.logicalID] = pc11ReferenceTierBounds{
			streamKey:                     s.streamKey,
			authorizedStandingTransition:  s.authorizedStandingTransition,
			minStandingNeed:               eligibleStandingMin,
			minHistoryNeed:                eligibleHistoryMin,
			expectedLeadingOmissionNotice: s.expectedLeadingOmissionNotice,
		}
	}

	return refSteps, tierBoundsByLID
}

func populatePC11ReferenceStepBins(
	spec *WorkloadStepSpec,
	profile promptcachesim.ResolvedProfile,
	s pc11ScriptedStepSpec,
	standingResident bool,
	eligibleStandingCap, eligibleHistoryCap int,
	eligibleStandingMin, eligibleHistoryMin int,
	authorizedWriteCap, nextHistCap int,
	minEligible, blockSize int,
	standingTTL, historyTTL time.Duration,
) {
	tailTotal := s.volatileTailTokens + s.framingAllowanceTokens
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix {
		refReadCap := pc11AlignAutomaticRead(eligibleStandingCap+eligibleHistoryCap, minEligible, blockSize)
		minReadFloor := pc11AlignAutomaticRead(eligibleStandingMin+eligibleHistoryMin, minEligible, blockSize)
		refTotal := s.standingWriteCapTokens + nextHistCap + tailTotal
		refUncached := max(0, refTotal-refReadCap)
		spec.ReferenceBins = promptcachesim.BillingBins{
			TotalInput: refTotal,
			Read:       refReadCap,
			Uncached:   refUncached,
		}
		spec.MaxUncachedTokens = refUncached
		spec.MinReadFloor = minReadFloor
		spec.EligibleNewContentUnits = 0
		return
	}

	refWriteByTTL := make(map[time.Duration]int)
	maxWriteByTTL := make(map[time.Duration]int)
	refReadCap := eligibleStandingCap + eligibleHistoryCap
	minReadFloor := eligibleStandingMin + eligibleHistoryMin
	refUncached := tailTotal

	if !standingResident && s.standingWriteCapTokens > 0 {
		if s.standingWriteCapTokens >= minEligible {
			refWriteByTTL[standingTTL] = s.standingWriteCapTokens
			maxWriteByTTL[standingTTL] = s.standingWriteCapTokens
		} else {
			refUncached += s.standingWriteCapTokens
		}
	}
	if authorizedWriteCap > 0 {
		if s.standingWriteCapTokens+nextHistCap >= minEligible {
			refWriteByTTL[historyTTL] += authorizedWriteCap
			maxWriteByTTL[historyTTL] += authorizedWriteCap
		} else {
			refUncached += authorizedWriteCap
		}
	}

	refTotal := refReadCap + refUncached
	for _, n := range refWriteByTTL {
		refTotal += n
	}
	spec.ReferenceBins = promptcachesim.BillingBins{
		TotalInput: refTotal,
		Read:       refReadCap,
		WriteByTTL: refWriteByTTL,
		Uncached:   refUncached,
	}
	spec.MaxUncachedTokens = refUncached
	spec.MaxWriteByTTL = maxWriteByTTL
	spec.MinReadFloor = minReadFloor
	if standingResident {
		spec.EligibleNewContentUnits = authorizedWriteCap
	}
}

type pc11OracleEvalState struct {
	candObs                []CandidateStepObservation
	aggBins                promptcachesim.BillingBins
	volatileTailViolations int
	standingHits           int
	standingRequired       int
	historyHits            int
	historyRequired        int
	exchangesEvaluated     int
}

func evaluatePC11ReferenceCeilingWithPlan(
	receipt PairedCaptureReceipt,
	winSpec host48WindowSpec,
	routeKind string,
	plan pc11ScriptedWorkloadPlan,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
) PC11ReferenceCeilingCellReport {
	workload := receipt.Summary.Workload
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	modelID := strings.TrimSpace(receipt.Summary.Model)
	profile := resolvePairedReplayProfile(routeKind, modelID, sched)
	if modelID == "" {
		modelID = profile.Model
	}

	report := PC11ReferenceCeilingCellReport{
		CellID:     cellID,
		Workload:   workload,
		WindowMode: winSpec.ID,
		Route:      routeKind,
		Model:      modelID,
		Violations: make([]PC11ReferenceCeilingViolation, 0),
	}

	requireExplicitCap := workload == "implementation_long" && winSpec.ID == "1m_explicit"
	for _, r := range validateReplaySummaryAgainstExpectedCell("candidate", receipt.Summary, cellID, workload, winSpec, routeKind, requireExplicitCap) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "cell_summary",
			Observed: r, Allowed: "valid_cell_metadata", PrimaryCause: "cell_summary_mismatch", Detail: r,
		})
	}
	for _, r := range validateReplayIndependentWorkloadCounts("candidate", workload, receipt) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "workload_counts",
			Observed: r, Allowed: "independent_workload_script", PrimaryCause: "workload_count_mismatch", Detail: r,
		})
	}
	if isSummaryContaminated(receipt.Summary) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "egress_isolation",
			Observed: fmt.Sprintf("blocked=%d", receipt.Summary.PostBootBlocked), Allowed: "0",
			PrimaryCause: "non_loopback_egress_detected", Detail: "candidate receipt recorded blocked non-loopback egress",
		})
	}
	for _, v := range validatePC11WorkloadOrdering(workload, receipt.Exchanges) {
		v.CellID = cellID
		report.Violations = append(report.Violations, v)
	}

	aligned := alignPC11PlanToCapturedExchanges(plan, receipt.Exchanges, modelID)
	refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(plan, aligned, profile, sched)
	state := replayPC11CandidateToOracle(&report, receipt, profile, counter, refSteps, tierBoundsByLID)
	oracleRep := EvaluateWorkloadCost(cellID, refSteps, state.candObs)
	populatePC11ReportFromOracle(&report, oracleRep, state, plan)
	report.Passed = len(report.Violations) == 0
	return report
}

func replayPC11CandidateToOracle(
	report *PC11ReferenceCeilingCellReport,
	receipt PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	refSteps []WorkloadStepSpec,
	tierBoundsByLID map[string]pc11ReferenceTierBounds,
) pc11OracleEvalState {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	refByLID := make(map[string]WorkloadStepSpec, len(refSteps))
	for _, rs := range refSteps {
		refByLID[rs.LogicalID] = rs
	}

	state := pc11OracleEvalState{
		candObs: make([]CandidateStepObservation, 0, len(receipt.Exchanges)),
		aggBins: promptcachesim.BillingBins{WriteByTTL: make(map[time.Duration]int)},
	}
	authorizedStandingSysHashes := make(map[string][]string)
	var prevTS time.Time

	for i, ex := range receipt.Exchanges {
		stepNum := i + 1
		reqTime, envReasons := validateExchangeEnvelope(i, ex, receipt.Summary, profile, prevTS, clock.Now())
		for _, r := range envReasons {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I18", Metric: "exchange_envelope",
				Observed: r, Allowed: "valid_envelope", PrimaryCause: "envelope_integrity_violation", Detail: r,
			})
		}
		if !reqTime.IsZero() && (prevTS.IsZero() || !reqTime.Before(prevTS)) && len(envReasons) == 0 {
			prevTS = reqTime
		}

		parsed, err := parsePairedExchangeWire(ex, profile, counter)
		if err != nil {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I18", Metric: "wire_parse",
				Observed: err.Error(), Allowed: "valid_wire_json", PrimaryCause: "wire_parse_error", Detail: err.Error(),
			})
			continue
		}
		for _, v := range parsed.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				state.volatileTailViolations++
				report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
					CellID: report.CellID, StepIndex: stepNum, Invariant: "I10", Metric: "volatile_tail_marker",
					Observed: "1", Allowed: "0", PrimaryCause: "marker_covers_volatile_tail",
					Detail: fmt.Sprintf("exchange %d placed cache marker over volatile tail", stepNum),
				})
			}
		}

		ns := promptcachesim.Namespace{
			RouteID:        ex.RouteID,
			Endpoint:       ex.Host,
			Model:          parsed.Model,
			AccountScope:   "candidate",
			WorkspaceScope: receipt.Summary.CellID,
		}
		simRes, err := sim.Simulate(promptcachesim.SimRequest{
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
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Invariant: "I10", Metric: "simulator_replay",
				Observed: err.Error(), Allowed: "ok", PrimaryCause: "simulate_error", Detail: err.Error(),
			})
			continue
		}

		bounds := tierBoundsByLID[ex.LogicalID]
		if bounds.streamKey != "" && (len(authorizedStandingSysHashes[bounds.streamKey]) == 0 || bounds.authorizedStandingTransition) {
			authorizedStandingSysHashes[bounds.streamKey] = pc11LeadingSystemHashes(parsed)
		}
		bounds.authorizedStandingSystemHashes = authorizedStandingSysHashes[bounds.streamKey]
		tierHits := extractPC11TierHits(simRes.Intervals, parsed, profile, bounds)
		if rs, ok := refByLID[ex.LogicalID]; ok {
			for _, reqTier := range rs.RequiredTierHits {
				switch reqTier {
				case "standing":
					state.standingRequired++
					if tierHits["standing"] {
						state.standingHits++
					}
				case "history":
					state.historyRequired++
					if tierHits["history"] {
						state.historyHits++
					}
				default:
				}
			}
		}

		state.candObs = append(state.candObs, CandidateStepObservation{
			LogicalID:                   ex.LogicalID,
			AttemptIndex:                1,
			StepIndex:                   stepNum,
			CallID:                      ex.LogicalID,
			ProducerKind:                modelcall.SessionProducerKind(ex.Producer),
			Route:                       ex.Route,
			Model:                       parsed.Model,
			Bins:                        simRes.Bins,
			TierHits:                    tierHits,
			WrittenEligibleContentUnits: simRes.Bins.TotalWrites(),
			SerializedInputTokens:       simRes.Bins.TotalInput,
		})

		state.exchangesEvaluated++
		state.aggBins.TotalInput += simRes.Bins.TotalInput
		state.aggBins.Read += simRes.Bins.Read
		state.aggBins.Uncached += simRes.Bins.Uncached
		for ttl, n := range simRes.Bins.WriteByTTL {
			state.aggBins.WriteByTTL[ttl] += n
		}
		clock.Advance(2 * time.Second)
	}
	return state
}

func populatePC11ReportFromOracle(
	report *PC11ReferenceCeilingCellReport,
	oracle WorkloadCostReport,
	state pc11OracleEvalState,
	plan pc11ScriptedWorkloadPlan,
) {
	for _, v := range oracle.Violations {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID:       report.CellID,
			StepIndex:    v.StepIndex,
			Invariant:    v.Invariant,
			Metric:       v.Cause,
			Observed:     v.Units,
			Allowed:      v.Allowance,
			PrimaryCause: v.Cause,
			Detail:       v.Detail,
		})
	}

	cpList := make([]PC11ReferenceCheckpointCost, 0, len(oracle.Checkpoints))
	for _, cp := range oracle.Checkpoints {
		cpList = append(cpList, PC11ReferenceCheckpointCost{
			Checkpoint:    cp.Checkpoint,
			StepIndex:     cp.StepIndex,
			CandidateCost: encodeReplayRational(cp.CandidateCost.BaseEquivalent, 4),
			ReferenceCost: encodeReplayRational(cp.ReferenceCost.BaseEquivalent, 4),
			WithinCeiling: cp.WithinCeiling,
		})
	}

	writeByTTL := make(map[string]int, len(state.aggBins.WriteByTTL))
	for ttl, n := range state.aggBins.WriteByTTL {
		if n > 0 {
			writeByTTL[ttl.String()] = n
		}
	}

	report.Observed = PC11ReferenceObserved{
		TotalCost:             encodeReplayRational(oracle.CandidateTotal.BaseEquivalent, 4),
		ReadRatio:             formatRatFloat(oracle.ReadExpectation.ObservedRatio),
		ReadNotApplicable:     oracle.ReadExpectation.NotApplicable,
		WriteAmp:              formatRatFloat(oracle.Amplification.Ratio),
		WriteAmpNotApplicable: oracle.Amplification.NotApplicable,
		Bins: PairedReplayTokenBins{
			TotalInput: state.aggBins.TotalInput,
			Read:       state.aggBins.Read,
			WriteTotal: state.aggBins.TotalWrites(),
			WriteByTTL: writeByTTL,
			Uncached:   state.aggBins.Uncached,
		},
		CheckpointCosts:             cpList,
		StandingTierHits:            state.standingHits,
		StandingTierRequired:        state.standingRequired,
		HistoryTierHits:             state.historyHits,
		HistoryTierRequired:         state.historyRequired,
		VolatileTailViolations:      state.volatileTailViolations,
		ExchangesEvaluated:          state.exchangesEvaluated,
		EligibleStandingDemandTotal: oracle.ReadExpectation.EligibleStandingDemand,
		EligibleHistoryDemandTotal:  oracle.ReadExpectation.EligibleHistoryDemand,
	}

	report.Allowed = PC11ReferenceAllowed{
		TotalCeiling:              encodeReplayRational(oracle.ReferenceTotal.BaseEquivalent, 4),
		CheckpointCeilings:        cpList,
		ReadFloorTokens:           oracle.ReadExpectation.ReferenceReadFloor,
		ReadFloorRatio:            formatRatFloat(oracle.ReadExpectation.ExpectedRatio),
		MaxWriteAmpRatio:          "1.0000",
		MaxVolatileTailViolations: 0,
		MaxForegroundInputTokens:  plan.inputs.MaxForegroundInputTokens,
		AuthorizedCutCount:        plan.authorizedCutCount,
		FirstAuthorizedCutStep:    plan.firstAuthorizedCutStep,
		AuthorizedCutSteps:        plan.authorizedCutSteps,
		DerivationInputs:          plan.inputs,
	}
}

// TestPC11IndependentReferenceCeilingsFromEnv replays all 48 candidate JSONL
// captures from PW_PAIRED_CANDIDATE_DIR against the independent PC03/PC10
// scripted residency and EvaluateWorkloadCost oracle. When the env var is
// unset, it returns cleanly so normal unit test runs skip env-gated replay.
func TestPC11IndependentReferenceCeilingsFromEnv(t *testing.T) {
	candDir := strings.TrimSpace(os.Getenv("PW_PAIRED_CANDIDATE_DIR"))
	if candDir == "" {
		return
	}
	pc11InstallScopedAnchorRegistry(t)

	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})

	entries, err := filepath.Glob(filepath.Join(candDir, "*.jsonl"))
	testutil.FailErr(t, "glob candidate captures", err)
	sort.Strings(entries)
	seenCellFile := make(map[string]string, len(entries))
	for _, p := range entries {
		rec, loadErr := LoadPairedCaptureReceipt(p)
		if loadErr != nil {
			t.Fatalf("load candidate capture %q: %v", p, loadErr)
		}
		if prev, dup := seenCellFile[rec.Summary.CellID]; dup {
			t.Fatalf("duplicate candidate capture for cell %q: %q and %q", rec.Summary.CellID, prev, p)
		}
		seenCellFile[rec.Summary.CellID] = p
	}

	expectedCells := len(host48Workloads) * len(host48WindowSpecs) * len(host48Routes)
	report := PC11ReferenceCeilingReport{
		EvidenceLabel:     replayEvidenceLabel,
		TariffLabel:       replayTariffLabel,
		CounterLabel:      replayCounterLabel,
		CounterIdentity:   counter.Identity,
		PriceScheduleName: sched.Name,
		CandidateDir:      candDir,
		ExpectedCells:     expectedCells,
		Cells:             make([]PC11ReferenceCeilingCellReport, 0, expectedCells),
	}

	var failedSummaries []string
	for _, workload := range host48Workloads {
		for _, winSpec := range host48WindowSpecs {
			for _, routeKind := range host48Routes {
				cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
				path := filepath.Join(candDir, pairedCaptureFileName(workload, winSpec.ID, routeKind))
				receipt, loadErr := LoadPairedCaptureReceipt(path)
				if loadErr != nil {
					cellRep := PC11ReferenceCeilingCellReport{
						CellID: cellID, Workload: workload, WindowMode: winSpec.ID, Route: routeKind, Passed: false,
						Violations: []PC11ReferenceCeilingViolation{{
							CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "candidate_capture",
							Observed: "missing_or_unreadable", Allowed: "present",
							PrimaryCause: "missing_candidate_cell", Detail: loadErr.Error(),
						}},
					}
					report.Cells = append(report.Cells, cellRep)
					report.FailedCells++
					failedSummaries = append(failedSummaries, fmt.Sprintf("%s: %s", cellID, loadErr.Error()))
					continue
				}
				manifest, manErr := lookupAllowanceManifest(manifests, workload, winSpec.ID)
				testutil.FailErr(t, "lookupAllowanceManifest", manErr)
				modelID := strings.TrimSpace(receipt.Summary.Model)
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				if modelID == "" {
					modelID = profile.Model
				}
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					workload, winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
				cellRep := evaluatePC11ReferenceCeilingWithPlan(receipt, winSpec, routeKind, plan, sched, counter)
				report.Cells = append(report.Cells, cellRep)
				if cellRep.Passed {
					report.PassedCells++
				} else {
					report.FailedCells++
					for _, v := range cellRep.Violations {
						failedSummaries = append(failedSummaries, fmt.Sprintf("%s step=%d [%s/%s] observed=%s allowed=%s (%s)",
							v.CellID, v.StepIndex, v.Invariant, v.PrimaryCause, v.Observed, v.Allowed, v.Detail))
					}
				}
			}
		}
	}
	report.EvaluatedCells = len(report.Cells)

	if outPath := strings.TrimSpace(os.Getenv("PW_REFERENCE_CEILING_REPORT_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_REFERENCE_CEILING_REPORT_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		raw, marshalErr := json.MarshalIndent(report, "", "  ")
		testutil.FailErr(t, "marshal reference ceiling report", marshalErr)
		testutil.FailErr(t, "write PW_REFERENCE_CEILING_REPORT_OUT", os.WriteFile(outPath, append(raw, '\n'), 0o600))
	}

	t.Logf("PC11 Independent Reference Ceilings: evaluated=%d/%d passed=%d failed=%d",
		report.EvaluatedCells, report.ExpectedCells, report.PassedCells, report.FailedCells)

	if report.EvaluatedCells != expectedCells || report.FailedCells > 0 {
		t.Fatalf("PC11 independent reference ceiling gate failed (%d/%d passed, %d failed):\n%s",
			report.PassedCells, report.ExpectedCells, report.FailedCells, strings.Join(failedSummaries, "\n"))
	}
}
