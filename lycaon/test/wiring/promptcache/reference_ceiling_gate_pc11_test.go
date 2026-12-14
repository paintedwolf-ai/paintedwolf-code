package promptcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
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
	Workload                  string `json:"workload"`
	WindowMode                string `json:"window_mode"`
	Route                     string `json:"route"`
	Model                     string `json:"model"`
	TariffName                string `json:"tariff_name"`
	PhysicalWindowTokens      int    `json:"physical_window_tokens"`
	EffectiveLiveBudgetTokens int    `json:"effective_live_budget_tokens"`
	MaxForegroundInputTokens  int    `json:"max_foreground_input_tokens"`
	PhysicalResidualTokens    int    `json:"physical_residual_tokens"`
	FramingAllowanceTokens    int    `json:"framing_allowance_tokens"`
	MinEligiblePrefixTokens   int    `json:"min_eligible_prefix_tokens"`
	ExpectedCoordCalls        int    `json:"expected_coord_calls"`
	ExpectedWorkerCalls       int    `json:"expected_worker_calls"`
	ExpectedMinUtilityCalls   int    `json:"expected_min_utility_calls"`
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

// PC11ReferenceAllowed summarizes the independently derived ceilings and floors
// computed by EvaluateWorkloadCost for one cell.
type PC11ReferenceAllowed struct {
	TotalCeiling              *PairedReplayRational         `json:"total_ceiling,omitempty"`
	CheckpointCeilings        []PC11ReferenceCheckpointCost `json:"checkpoint_ceilings"`
	ReadFloorTokens           int                           `json:"read_floor_tokens"`
	ReadFloorRatio            string                        `json:"read_floor_ratio,omitempty"`
	MaxWriteAmpRatio          string                        `json:"max_write_amp_ratio"`
	MaxVolatileTailViolations int                           `json:"max_volatile_tail_violations"`
	MaxForegroundInputTokens  int                           `json:"max_foreground_input_tokens"`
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

type pc11WirePrefix struct {
	standingEnd        int
	standingDigest     string
	historyEnd         int
	historyPrefixSteps []pc11HistoryPrefixStep
	volatileTailTokens int
}

type pc11HistoryPrefixStep struct {
	tokensFromStanding int
	totalTokens        int
	digest             string
}

type pc11ResidentEntry struct {
	prefixTokens int
	expiresAt    time.Time
}

type pc11ProducerStanding struct {
	digest string
	tokens int
}

// pc11ScriptedResidency simulates independent prefix publication, residency,
// and TTL expiry by producer, prefix identity, and tier without consulting
// candidate cache markers or observed candidate billing bins.
type pc11ScriptedResidency struct {
	standingByStream map[string]pc11ProducerStanding
	entries          map[string]pc11ResidentEntry
}

func newPC11ScriptedResidency() *pc11ScriptedResidency {
	return &pc11ScriptedResidency{
		standingByStream: make(map[string]pc11ProducerStanding),
		entries:          make(map[string]pc11ResidentEntry),
	}
}

func (r *pc11ScriptedResidency) isResident(key string, at time.Time) (pc11ResidentEntry, bool) {
	ent, ok := r.entries[key]
	if !ok {
		return pc11ResidentEntry{}, false
	}
	if !ent.expiresAt.IsZero() && !at.Before(ent.expiresAt) {
		return pc11ResidentEntry{}, false
	}
	return ent, true
}

func (r *pc11ScriptedResidency) publish(key string, tokens int, ttl time.Duration, at time.Time) {
	if tokens <= 0 {
		return
	}
	var exp time.Time
	if ttl > 0 {
		exp = at.Add(ttl)
	}
	r.entries[key] = pc11ResidentEntry{
		prefixTokens: tokens,
		expiresAt:    exp,
	}
}

func pc11DigestParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func decomposePC11WirePrefix(parsed *promptcachesim.ParsedRequest) pc11WirePrefix {
	standingHash := sha256.New()
	_, _ = standingHash.Write([]byte(parsed.ControlsDigest))
	_, _ = standingHash.Write([]byte{0})

	var out pc11WirePrefix
	standingDone := false
	cumTokens := 0
	var historyRunning string

	for _, pos := range parsed.Positions {
		isStanding := !standingDone && (pos.Section == promptcachesim.LocationTools || pos.Section == promptcachesim.LocationSystem)
		if isStanding {
			_, _ = standingHash.Write([]byte(pos.FramingKey))
			_, _ = standingHash.Write([]byte{0})
			_, _ = standingHash.Write([]byte(pos.ContentHash))
			_, _ = standingHash.Write([]byte{0})
			cumTokens += pos.Tokens
			out.standingEnd = cumTokens
			continue
		}
		if !standingDone {
			standingDone = true
			out.standingDigest = hex.EncodeToString(standingHash.Sum(nil))
			historyRunning = out.standingDigest
			out.historyEnd = out.standingEnd
		}
		if pos.Volatile {
			out.volatileTailTokens += pos.Tokens
			continue
		}
		cumTokens += pos.Tokens
		historyRunning = pc11DigestParts(historyRunning, pos.FramingKey, pos.ContentHash)
		out.historyEnd = cumTokens
		out.historyPrefixSteps = append(out.historyPrefixSteps, pc11HistoryPrefixStep{
			tokensFromStanding: cumTokens - out.standingEnd,
			totalTokens:        cumTokens,
			digest:             historyRunning,
		})
	}
	if !standingDone {
		out.standingDigest = hex.EncodeToString(standingHash.Sum(nil))
		out.historyEnd = out.standingEnd
	}
	return out
}

func extractPC11TierHits(
	intervals []promptcachesim.IntervalRecord,
	standingEnd int,
	eligibleHistoryEnd int,
) map[string]bool {
	readPrefixEnd := 0
	for _, iv := range intervals {
		if iv.Bin == "read" && iv.StartTokens == readPrefixEnd && iv.EndTokens > readPrefixEnd {
			readPrefixEnd = iv.EndTokens
		}
	}
	hits := make(map[string]bool, 2)
	if standingEnd > 0 && readPrefixEnd >= standingEnd {
		hits["standing"] = true
	}
	if eligibleHistoryEnd > standingEnd && readPrefixEnd >= eligibleHistoryEnd {
		hits["history"] = true
	}
	return hits
}

func pc11CheckpointLabel(workload, producer string, coordStep, workerStep int) string {
	switch workload {
	case "review_short":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 20 || coordStep == 40) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "implementation_long":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 100 || coordStep == 200 || coordStep == 300) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "restart_mid_session":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 150 || coordStep == 300) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
	case "worker_fanout":
		if producer == string(modelcall.ProducerCoordinator) && (coordStep == 1 || coordStep == 4) {
			return fmt.Sprintf("coord_%d", coordStep)
		}
		if producer == string(modelcall.ProducerWorker) && workerStep == 6 {
			return "workers_complete"
		}
	default:
	}
	return ""
}

func lookupAllowanceManifest(
	manifests []AllowanceManifest,
	workload, windowMode string,
) (AllowanceManifest, error) {
	for _, m := range manifests {
		if m.WorkloadID == workload && m.WindowCellID == windowMode {
			return m, nil
		}
	}
	return AllowanceManifest{}, fmt.Errorf("allowance manifest missing for %s/%s", workload, windowMode)
}

func findProducerAllowance(
	inv []ProducerOccurrenceAllowance,
	kind modelcall.SessionProducerKind,
) (ProducerOccurrenceAllowance, bool) {
	for _, item := range inv {
		if item.Kind == kind {
			return item, true
		}
	}
	return ProducerOccurrenceAllowance{}, false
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

func buildPC11StepReference(
	ex PairedCapturedExchange,
	stepNum int,
	checkpoint string,
	parsed *promptcachesim.ParsedRequest,
	prefix pc11WirePrefix,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
	residency *pc11ScriptedResidency,
	reqTime time.Time,
	maxForegroundInput int,
	physicalResidual int,
	framingAllowance int,
) (WorkloadStepSpec, int, int) {
	prodKind := modelcall.SessionProducerKind(ex.Producer)
	streamKey := fmt.Sprintf("%s|%s|%s|%s", ex.RouteID, parsed.Model, ex.Producer, ex.SessionID)
	nsPrefix := fmt.Sprintf("%s|%s|%s", ex.RouteID, ex.Host, parsed.Model)
	minEligible := profile.Bounds.MinEligible

	// Establish canonical standing identity on first dispatch of each stream.
	canonicalStanding, hasStream := residency.standingByStream[streamKey]
	if !hasStream {
		canonicalStanding = pc11ProducerStanding{digest: prefix.standingDigest, tokens: prefix.standingEnd}
		residency.standingByStream[streamKey] = canonicalStanding
	}

	standingTTL := time.Duration(profile.Policy.Lifetime.Standing)
	historyTTL := time.Duration(profile.Policy.Lifetime.History)
	if profile.Lookup == promptcachesim.LookupAutomaticPrefix && profile.Residency != nil {
		standingTTL = profile.Residency.ColdAfter
		historyTTL = profile.Residency.ColdAfter
	}

	standingKey := nsPrefix + "|standing|" + canonicalStanding.digest
	_, standingResident := residency.isResident(standingKey, reqTime)

	// Find longest resident & unexpired history prefix matching this request.
	residentHistoryTokens := 0
	if standingResident && prefix.standingDigest == canonicalStanding.digest {
		for _, hs := range prefix.historyPrefixSteps {
			hKey := nsPrefix + "|history|" + hs.digest
			if _, ok := residency.isResident(hKey, reqTime); ok {
				residentHistoryTokens = hs.tokensFromStanding
			}
		}
	}

	// Publish current standing and history prefixes in the independent reference model.
	if prefix.standingEnd >= minEligible {
		residency.publish(nsPrefix+"|standing|"+prefix.standingDigest, prefix.standingEnd, standingTTL, reqTime)
	}
	if len(prefix.historyPrefixSteps) > 0 {
		last := prefix.historyPrefixSteps[len(prefix.historyPrefixSteps)-1]
		if last.totalTokens >= minEligible {
			residency.publish(nsPrefix+"|history|"+last.digest, last.totalTokens, historyTTL, reqTime)
		}
	}

	usableInput := physicalResidual
	if prodKind == modelcall.ProducerCoordinator || prodKind == modelcall.ProducerWorker {
		usableInput = maxForegroundInput
	}

	eligibleStanding := 0
	eligibleHistory := 0
	var requiredTiers []string
	if standingResident && canonicalStanding.tokens >= minEligible {
		eligibleStanding = canonicalStanding.tokens
		requiredTiers = append(requiredTiers, "standing")
	}
	if residentHistoryTokens > 0 && eligibleStanding+residentHistoryTokens >= minEligible {
		eligibleHistory = residentHistoryTokens
		requiredTiers = append(requiredTiers, "history")
	}

	historyTotal := max(0, prefix.historyEnd-prefix.standingEnd)
	newHistoryTokens := max(0, historyTotal-residentHistoryTokens)

	spec := WorkloadStepSpec{
		LogicalID:                             ex.LogicalID,
		AttemptIndex:                          1,
		StepIndex:                             stepNum,
		Checkpoint:                            checkpoint,
		ProducerKind:                          prodKind,
		Route:                                 ex.Route,
		Model:                                 parsed.Model,
		IsColdBoundary:                        !standingResident,
		PriceSchedule:                         sched,
		EligibleStandingDemand:                eligibleStanding,
		EligibleHistoryDemand:                 eligibleHistory,
		RequiredTierHits:                      requiredTiers,
		SessionUsableInput:                    usableInput,
		ProviderUsableInputAfterOutputReserve: usableInput,
	}

	if profile.Lookup == promptcachesim.LookupAutomaticPrefix {
		blockSize := 0
		if profile.Residency != nil {
			blockSize = profile.Residency.BlockSizeTokens
		}
		refRead := pc11AlignAutomaticRead(eligibleStanding+eligibleHistory, minEligible, blockSize)
		authorizedTail := min(prefix.volatileTailTokens, framingAllowance)
		refTotal := canonicalStanding.tokens + historyTotal + authorizedTail
		refUncached := max(0, refTotal-refRead)
		spec.ReferenceBins = promptcachesim.BillingBins{
			TotalInput: refTotal,
			Read:       refRead,
			Uncached:   refUncached,
		}
		spec.MaxUncachedTokens = refUncached
		spec.MinReadFloor = refRead
		spec.EligibleNewContentUnits = 0
		return spec, canonicalStanding.tokens, eligibleStanding + eligibleHistory
	}

	// Explicit breakpoints route (direct_claude): charge standing 1h ONCE on
	// cold boundary, new/reprocessed history 5m ONCE per dispatch, and cap
	// uncached tail strictly by the independent manifest framing allowance.
	refWriteByTTL := make(map[time.Duration]int)
	maxWriteByTTL := make(map[time.Duration]int)
	refRead := eligibleStanding + eligibleHistory
	authorizedTail := min(prefix.volatileTailTokens, framingAllowance)
	refUncached := authorizedTail

	if !standingResident {
		if canonicalStanding.tokens >= minEligible {
			refWriteByTTL[standingTTL] = canonicalStanding.tokens
			maxWriteByTTL[standingTTL] = canonicalStanding.tokens
		} else {
			refUncached += canonicalStanding.tokens
		}
	}
	if newHistoryTokens > 0 {
		if prefix.historyEnd >= minEligible {
			refWriteByTTL[historyTTL] += newHistoryTokens
			maxWriteByTTL[historyTTL] += newHistoryTokens
		} else {
			refUncached += newHistoryTokens
		}
	}

	refTotal := refRead + refUncached
	for _, n := range refWriteByTTL {
		refTotal += n
	}
	spec.ReferenceBins = promptcachesim.BillingBins{
		TotalInput: refTotal,
		Read:       refRead,
		WriteByTTL: refWriteByTTL,
		Uncached:   refUncached,
	}
	spec.MaxUncachedTokens = refUncached
	spec.MaxWriteByTTL = maxWriteByTTL
	spec.MinReadFloor = refRead
	if standingResident {
		spec.EligibleNewContentUnits = newHistoryTokens
	}
	return spec, canonicalStanding.tokens, eligibleStanding + eligibleHistory
}

func validatePC11WorkloadOrdering(workload string, exchanges []PairedCapturedExchange) []PC11ReferenceCeilingViolation {
	if workload != "worker_fanout" {
		return nil
	}
	var firstCoord, firstWorker, lastWorker, lastCoord int
	for i, ex := range exchanges {
		step := i + 1
		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			if firstCoord == 0 {
				firstCoord = step
			}
			lastCoord = step
		case string(modelcall.ProducerWorker):
			if firstWorker == 0 {
				firstWorker = step
			}
			lastWorker = step
		default:
		}
	}
	var out []PC11ReferenceCeilingViolation
	if firstCoord == 0 || firstWorker == 0 || firstCoord > firstWorker || lastCoord < lastWorker {
		out = append(out, PC11ReferenceCeilingViolation{
			StepIndex:    0,
			Invariant:    "I18",
			Metric:       "producer_ordering",
			Observed:     fmt.Sprintf("coord=[%d..%d],worker=[%d..%d]", firstCoord, lastCoord, firstWorker, lastWorker),
			Allowed:      "coord_before_and_after_workers",
			PrimaryCause: "producer_order_violated",
			Detail:       "worker_fanout requires coordinator dispatch before workers and coordinator synthesis after workers",
		})
	}
	return out
}

type pc11OracleEvalState struct {
	refSteps               []WorkloadStepSpec
	candObs                []CandidateStepObservation
	aggBins                promptcachesim.BillingBins
	volatileTailViolations int
	standingHits           int
	standingRequired       int
	historyHits            int
	historyRequired        int
	exchangesEvaluated     int
}

func evaluatePC11ReferenceCeilingCell(
	receipt PairedCaptureReceipt,
	winSpec host48WindowSpec,
	routeKind string,
	manifests []AllowanceManifest,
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

	manifest, err := lookupAllowanceManifest(manifests, workload, winSpec.ID)
	if err != nil {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "allowance_manifest",
			Observed: "missing", Allowed: "present", PrimaryCause: "missing_manifest", Detail: err.Error(),
		})
		return report
	}
	coordAllow, ok := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "allowance_manifest",
			Observed: "missing_coordinator", Allowed: "present", PrimaryCause: "missing_manifest", Detail: "manifest missing coordinator allowance",
		})
		return report
	}
	wSpec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Invariant: "I18", Metric: "workload_spec",
			Observed: workload, Allowed: "known_pc03_workload", PrimaryCause: "unknown_workload", Detail: fmt.Sprintf("unknown workload %q", workload),
		})
		return report
	}

	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	framingAllowance := max(64, coordAllow.FramingAllowanceTokens)
	inputs := PC11ReferenceDerivationInputs{
		Workload:                  workload,
		WindowMode:                winSpec.ID,
		Route:                     routeKind,
		Model:                     modelID,
		TariffName:                sched.Name,
		PhysicalWindowTokens:      manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens: manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:  coordAllow.MaxInputTokensPerSend,
		PhysicalResidualTokens:    physicalResidual,
		FramingAllowanceTokens:    framingAllowance,
		MinEligiblePrefixTokens:   profile.Bounds.MinEligible,
		ExpectedCoordCalls:        wSpec.coordCalls,
		ExpectedWorkerCalls:       wSpec.workerCalls,
		ExpectedMinUtilityCalls:   wSpec.minUtilityCalls,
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

	state := replayPC11CellToOracle(&report, receipt, profile, sched, counter, inputs)
	oracleRep := EvaluateWorkloadCost(cellID, state.refSteps, state.candObs)
	populatePC11ReportFromOracle(&report, oracleRep, state, inputs)
	report.Passed = len(report.Violations) == 0
	return report
}

func replayPC11CellToOracle(
	report *PC11ReferenceCeilingCellReport,
	receipt PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
	inputs PC11ReferenceDerivationInputs,
) pc11OracleEvalState {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)
	residency := newPC11ScriptedResidency()

	state := pc11OracleEvalState{
		refSteps: make([]WorkloadStepSpec, 0, len(receipt.Exchanges)),
		candObs:  make([]CandidateStepObservation, 0, len(receipt.Exchanges)),
		aggBins:  promptcachesim.BillingBins{WriteByTTL: make(map[time.Duration]int)},
	}
	var prevTS time.Time
	var coordStep, workerStep int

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

		switch ex.Producer {
		case string(modelcall.ProducerCoordinator):
			coordStep++
		case string(modelcall.ProducerWorker):
			workerStep++
		default:
		}
		cp := pc11CheckpointLabel(receipt.Summary.Workload, ex.Producer, coordStep, workerStep)
		prefix := decomposePC11WirePrefix(parsed)
		refSpec, standingEnd, eligibleHistoryEnd := buildPC11StepReference(
			ex, stepNum, cp, parsed, prefix, profile, sched, residency, reqTime,
			inputs.MaxForegroundInputTokens, inputs.PhysicalResidualTokens, inputs.FramingAllowanceTokens,
		)
		tierHits := extractPC11TierHits(simRes.Intervals, standingEnd, eligibleHistoryEnd)

		for _, reqTier := range refSpec.RequiredTierHits {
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

		state.refSteps = append(state.refSteps, refSpec)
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
	inputs PC11ReferenceDerivationInputs,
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
		MaxForegroundInputTokens:  inputs.MaxForegroundInputTokens,
		DerivationInputs:          inputs,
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
				cellRep := evaluatePC11ReferenceCeilingCell(receipt, winSpec, routeKind, manifests, sched, counter)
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

type pc11SyntheticMutator struct {
	mutateStanding    func(coordStep int, standing string) string
	extraTail         func(coordStep int) string
	omitHistoryMarker func(coordStep int) bool
}

func stripAnthropicHistoryCacheControl(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	var payload map[string]any
	testutil.FailErr(t, "unmarshal anthropic wire payload", json.Unmarshal(raw, &payload))
	if msgs, ok := payload["messages"].([]any); ok {
		for _, m := range msgs {
			msgMap, ok := m.(map[string]any)
			if !ok {
				continue
			}
			blocks, ok := msgMap["content"].([]any)
			if !ok {
				continue
			}
			for _, b := range blocks {
				if bMap, ok := b.(map[string]any); ok {
					delete(bMap, "cache_control")
				}
			}
		}
	}
	out, err := json.Marshal(payload)
	testutil.FailErr(t, "marshal stripped anthropic wire payload", err)
	return out
}

func makeSyntheticPassingReviewShortReceipt(
	t *testing.T,
	winSpec host48WindowSpec,
	routeKind string,
	mut pc11SyntheticMutator,
) PairedCaptureReceipt {
	t.Helper()
	const (
		workload = "review_short"
		modelID  = "claude-sonnet-4-6"
	)
	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	routeID := fmt.Sprintf("pc03-h48-%s-%s-%s", workload, winSpec.ID, routeKind)
	baseStanding := strings.Repeat("standing ", 2200)
	baseTime := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	exchanges := make([]PairedCapturedExchange, 0, 41)
	history := make([]string, 0, 40)
	for step := 1; step <= 40; step++ {
		history = append(history, fmt.Sprintf("turn-%03d %s", step, strings.Repeat("evidence ", 18)))
		standing := baseStanding
		if mut.mutateStanding != nil {
			standing = mut.mutateStanding(step, standing)
		}
		tail := fmt.Sprintf("tail-%03d", step)
		if mut.extraTail != nil {
			if extra := mut.extraTail(step); extra != "" {
				tail += " " + extra
			}
		}
		body := buildAnthropicWireJSONForModel(t, modelID, standing, history, tail, false)
		if mut.omitHistoryMarker != nil && mut.omitHistoryMarker(step) {
			body = stripAnthropicHistoryCacheControl(t, body)
		}
		exchanges = append(exchanges, PairedCapturedExchange{
			Sequence:        step,
			Timestamp:       baseTime.Add(time.Duration(step) * 2 * time.Second).Format(time.RFC3339Nano),
			Method:          "POST",
			Path:            "/v1/messages",
			Route:           "POST /v1/messages",
			RouteID:         routeID,
			Model:           modelID,
			Producer:        string(modelcall.ProducerCoordinator),
			LogicalID:       fmt.Sprintf("boot1:coord-%03d", step),
			SessionID:       "sess-review-short",
			StepIndex:       step,
			Host:            "127.0.0.1:9999",
			RemoteAddr:      "127.0.0.1:9999",
			Headers:         map[string][]string{"Content-Type": {"application/json"}},
			RawBody:         body,
			StatusCode:      200,
			HasVolatileTail: routeKind == "direct_claude",
		})
	}

	titleBody := buildAnthropicWireJSONForModel(t, modelID, "generate session title", []string{"review request"}, "title", false)
	exchanges = append(exchanges, PairedCapturedExchange{
		Sequence:        41,
		Timestamp:       baseTime.Add(82 * time.Second).Format(time.RFC3339Nano),
		Method:          "POST",
		Path:            "/v1/messages",
		Route:           "POST /v1/messages",
		RouteID:         routeID,
		Model:           modelID,
		Producer:        string(modelcall.ProducerSessionTitle),
		Purpose:         "session_title",
		LogicalID:       "boot1:title-001",
		SessionID:       "sess-review-short",
		StepIndex:       41,
		Host:            "127.0.0.1:9999",
		RemoteAddr:      "127.0.0.1:9999",
		Headers:         map[string][]string{"Content-Type": {"application/json"}},
		RawBody:         titleBody,
		StatusCode:      200,
		HasVolatileTail: routeKind == "direct_claude",
	})

	return PairedCaptureReceipt{
		Summary: PairedCaptureSummary{
			CellID:           cellID,
			Workload:         workload,
			WindowMode:       winSpec.ID,
			WindowTokens:     winSpec.WindowTokens,
			WindowSource:     winSpec.WindowSource,
			Route:            routeKind,
			RouteID:          routeID,
			Model:            modelID,
			DeciderMode:      candidatePairedDeciderMode,
			Outcome:          "complete",
			TotalExchanges:   len(exchanges),
			CoordinatorCalls: 40,
			WorkerCalls:      0,
			UtilityCalls:     1,
			FirstCoordTools:  1,
			Completion: PairedCompletionEvidence{
				FilesRead:            37,
				RecallStep1IndexOK:   true,
				RecallStep2RecordOK:  true,
				RecallSentinelOnWire: true,
				RecallSourceVerified: true,
			},
		},
		Exchanges: exchanges,
	}
}

func hasPC11Violation(
	violations []PC11ReferenceCeilingViolation,
	invariant, cause string,
	step int,
) bool {
	for _, v := range violations {
		if (invariant == "" || v.Invariant == invariant) &&
			(cause == "" || v.PrimaryCause == cause) &&
			(step == 0 || v.StepIndex == step) {
			return true
		}
	}
	return false
}

// TestPC11IndependentReferenceCeilingMutationRejected verifies that a clean
// synthetic receipt passes the independent reference ceiling gate, and that all
// three negative controls are rejected with exact step and invariant
// localization:
//
//	(a) a single missing eligible tier (history miss) amid high standing reads,
//	(b) excess warm writes beyond authorized new/reprocessed content, and
//	(c) one extra uncached chunk well within the total input cap.
func TestPC11IndependentReferenceCeilingMutationRejected(t *testing.T) {
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})
	winSpec := host48WindowSpec{
		ID:           "131k_auto",
		WindowTokens: 131072,
		WindowSource: compaction.WindowSourceAuto,
	}

	control := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", pc11SyntheticMutator{})
	controlRep := evaluatePC11ReferenceCeilingCell(control, winSpec, "direct_claude", manifests, sched, counter)
	if !controlRep.Passed || len(controlRep.Violations) != 0 {
		t.Fatalf("clean synthetic control receipt failed reference ceiling gate: %+v", controlRep.Violations)
	}

	t.Run("missing_eligible_history_tier_amid_high_reads", func(t *testing.T) {
		mutated := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", pc11SyntheticMutator{
			omitHistoryMarker: func(step int) bool { return step == 20 },
		})
		rep := evaluatePC11ReferenceCeilingCell(mutated, winSpec, "direct_claude", manifests, sched, counter)
		if rep.Passed {
			t.Fatalf("expected missing history tier at step 20 to fail gate (standing_hits=%d/%d history_hits=%d/%d read_ratio=%s)",
				rep.Observed.StandingTierHits, rep.Observed.StandingTierRequired,
				rep.Observed.HistoryTierHits, rep.Observed.HistoryTierRequired, rep.Observed.ReadRatio)
		}
		if !hasPC11Violation(rep.Violations, "I12", "missing_tier_hit", 20) {
			t.Fatalf("expected I12/missing_tier_hit at step 20, got %+v", rep.Violations)
		}
	})

	t.Run("excess_warm_writes_beyond_authorized_content", func(t *testing.T) {
		mutated := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", pc11SyntheticMutator{
			mutateStanding: func(step int, standing string) string {
				if step == 15 {
					return "mutated-warm-standing " + standing
				}
				return standing
			},
		})
		rep := evaluatePC11ReferenceCeilingCell(mutated, winSpec, "direct_claude", manifests, sched, counter)
		if rep.Passed {
			t.Fatalf("expected excess warm writes at step 15 to fail gate (write_amp=%s)", rep.Observed.WriteAmp)
		}
		if !hasPC11Violation(rep.Violations, "I11", "physical_amplification_exceeded", 15) {
			t.Fatalf("expected I11/physical_amplification_exceeded at step 15, got %+v", rep.Violations)
		}
		if !hasPC11Violation(rep.Violations, "I10", "write_ttl_mismatch", 15) {
			t.Fatalf("expected I10/write_ttl_mismatch at step 15, got %+v", rep.Violations)
		}
	})

	t.Run("extra_uncached_chunk_within_input_cap", func(t *testing.T) {
		chunk := strings.Repeat("extra_uncached_chunk ", 400) // ~2,100 tokens, total input << 98,304 live cap
		mutated := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", pc11SyntheticMutator{
			extraTail: func(step int) string {
				if step == 10 {
					return chunk
				}
				return ""
			},
		})
		rep := evaluatePC11ReferenceCeilingCell(mutated, winSpec, "direct_claude", manifests, sched, counter)
		if rep.Passed {
			t.Fatalf("expected extra uncached chunk at step 10 to fail gate (observed=%+v allowed=%+v)",
				rep.Observed.TotalCost, rep.Allowed.TotalCeiling)
		}
		if !hasPC11Violation(rep.Violations, "I10", "uncached_surplus", 10) {
			t.Fatalf("expected I10/uncached_surplus at step 10, got %+v", rep.Violations)
		}
		if !hasPC11Violation(rep.Violations, "I18", "cumulative_cost_exceeded", 20) {
			t.Fatalf("expected I18/cumulative_cost_exceeded at checkpoint step 20, got %+v", rep.Violations)
		}
	})
}

func host48WindowModeIDs() []string {
	ids := make([]string, len(host48WindowSpecs))
	for i, w := range host48WindowSpecs {
		ids[i] = w.ID
	}
	return ids
}

// TestPC11ValidateCombined48CellInventoryFromEnv merges all shard*.json
// inventory files in PW_COMBINED_48CELL_INVENTORY_DIR and enforces that all 48
// cells are present with outcome passed_positive (requireAll48Positive=true).
// Returns cleanly when the env var is unset.
func TestPC11ValidateCombined48CellInventoryFromEnv(t *testing.T) {
	invDir := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_DIR"))
	if invDir == "" {
		return
	}

	paths, err := filepath.Glob(filepath.Join(invDir, "shard*.json"))
	testutil.FailErr(t, "glob shard*.json", err)
	sort.Strings(paths)
	if len(paths) == 0 {
		t.Fatalf("no shard*.json files found in %q", invDir)
	}

	merged, err := MergeAndValidateSharded48CellInventories(
		paths, host48Workloads, host48WindowModeIDs(), host48Routes, true,
	)
	testutil.FailErr(t, "MergeAndValidateSharded48CellInventories(requireAll48Positive=true)", err)

	t.Logf("PC11 Combined 48-Cell Inventory verified: shards=%d total_cells=%d passed_positive=%d expected_pre_pc07_refusals=%d failed=%d",
		len(paths), merged.TotalCells, merged.PassedPositive, merged.ExpectedPrePC07Refusals, merged.Failed)

	if outPath := strings.TrimSpace(os.Getenv("PW_COMBINED_48CELL_INVENTORY_OUT")); outPath != "" {
		testutil.FailErr(t, "mkdir PW_COMBINED_48CELL_INVENTORY_OUT", os.MkdirAll(filepath.Dir(outPath), 0o755))
		encoded, marshalErr := merged.MarshalJSONSummary()
		testutil.FailErr(t, "MarshalJSONSummary", marshalErr)
		testutil.FailErr(t, "write PW_COMBINED_48CELL_INVENTORY_OUT", os.WriteFile(outPath, []byte(encoded+"\n"), 0o600))
	}
}

// TestPC11ValidateCombined48CellInventoryRejectsIncomplete verifies that
// MergeAndValidateSharded48CellInventories(..., requireAll48Positive=true)
// accepts a complete 48-cell positive inventory and rejects a missing cell or
// non-positive outcome.
func TestPC11ValidateCombined48CellInventoryRejectsIncomplete(t *testing.T) {
	windowModes := host48WindowModeIDs()
	allCells := make([]HostWorkloadCellInventory, 0, 48)
	for _, w := range host48Workloads {
		for _, wm := range windowModes {
			for _, r := range host48Routes {
				allCells = append(allCells, HostWorkloadCellInventory{
					CellID:     fmt.Sprintf("%s/%s/%s", w, wm, r),
					Workload:   w,
					WindowMode: wm,
					Route:      r,
					Outcome:    HostCellOutcomePassedPositive,
				})
			}
		}
	}

	writeShards := func(t *testing.T, cells []HostWorkloadCellInventory) []string {
		t.Helper()
		dir := t.TempDir()
		mid := len(cells) / 2
		parts := [][]HostWorkloadCellInventory{cells[:mid], cells[mid:]}
		paths := make([]string, 0, len(parts))
		for i, part := range parts {
			summary := BuildHost48CellInventorySummary(part)
			encoded, err := summary.MarshalJSONSummary()
			testutil.FailErr(t, "marshal shard", err)
			p := filepath.Join(dir, fmt.Sprintf("shard%d.json", i+1))
			testutil.FailErr(t, "write shard", os.WriteFile(p, []byte(encoded+"\n"), 0o600))
			paths = append(paths, p)
		}
		return paths
	}

	// Positive control: all 48 cells passed_positive across 2 shards.
	completePaths := writeShards(t, allCells)
	merged, err := MergeAndValidateSharded48CellInventories(completePaths, host48Workloads, windowModes, host48Routes, true)
	testutil.FailErr(t, "complete 48-cell positive inventory", err)
	if merged.TotalCells != 48 || merged.PassedPositive != 48 || merged.ExpectedPrePC07Refusals != 0 || merged.Failed != 0 {
		t.Fatalf("unexpected merged counts: %+v", merged)
	}

	t.Run("missing_cell", func(t *testing.T) {
		incomplete := append([]HostWorkloadCellInventory(nil), allCells[:47]...)
		paths := writeShards(t, incomplete)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when 1 of 48 cells is missing")
		}
	})

	t.Run("non_positive_outcome", func(t *testing.T) {
		nonPositive := append([]HostWorkloadCellInventory(nil), allCells...)
		nonPositive[0].Outcome = HostCellOutcomeExpectedPrePC07Refusal
		paths := writeShards(t, nonPositive)
		if _, err := MergeAndValidateSharded48CellInventories(paths, host48Workloads, windowModes, host48Routes, true); err == nil {
			t.Fatal("expected error when requireAll48Positive=true and a cell has expected_pre_pc07_refusal")
		}
	})
}
