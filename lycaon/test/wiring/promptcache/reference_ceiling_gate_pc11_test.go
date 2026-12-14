package promptcache

import (
	"encoding/json"
	"fmt"
	"math/big"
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
// gate failure to exact cell, step, metric, observed/allowed values, and cause.
type PC11ReferenceCeilingViolation struct {
	CellID       string `json:"cell_id"`
	StepIndex    int    `json:"step_index"`
	Metric       string `json:"metric"`
	Observed     string `json:"observed"`
	Allowed      string `json:"allowed"`
	PrimaryCause string `json:"primary_cause"`
	Detail       string `json:"detail"`
}

// PC11ReferenceCheckpointCost records observed vs allowed cumulative cost at
// one deterministic workload checkpoint.
type PC11ReferenceCheckpointCost struct {
	Checkpoint string                `json:"checkpoint"`
	StepIndex  int                   `json:"step_index"`
	Cost       *PairedReplayRational `json:"cost"`
}

// PC11ReferenceDerivationInputs records the static YAML and workload inputs
// used to derive the independent reference budget (zero dependence on observed
// candidate usage or baseline cost).
type PC11ReferenceDerivationInputs struct {
	Workload                    string `json:"workload"`
	WindowMode                  string `json:"window_mode"`
	Route                       string `json:"route"`
	Model                       string `json:"model"`
	TariffName                  string `json:"tariff_name"`
	PhysicalWindowTokens        int    `json:"physical_window_tokens"`
	EffectiveLiveBudgetTokens   int    `json:"effective_live_budget_tokens"`
	MaxForegroundInputTokens    int    `json:"max_foreground_input_tokens"`
	CoordStandingCapTokens      int    `json:"coord_standing_cap_tokens"`
	WorkerStandingCapTokens     int    `json:"worker_standing_cap_tokens"`
	PerTurnNewTokensAllowance   int    `json:"per_turn_new_tokens_allowance"`
	FramingAllowanceTokens      int    `json:"framing_allowance_tokens"`
	SummaryInputAllowanceTokens int    `json:"summary_input_allowance_tokens"`
	ExpectedCoordCalls          int    `json:"expected_coord_calls"`
	ExpectedWorkerCalls         int    `json:"expected_worker_calls"`
	ExpectedMinUtilityCalls     int    `json:"expected_min_utility_calls"`
	AllowedContractionEvents    int    `json:"allowed_contraction_events"`
}

// PC11ReferenceObserved summarizes simulator-replayed metrics for one cell.
type PC11ReferenceObserved struct {
	TotalCost                 *PairedReplayRational         `json:"total_cost,omitempty"`
	ReadRatio                 string                        `json:"read_ratio,omitempty"`
	CoordinatorWarmReadRatio  string                        `json:"coordinator_warm_read_ratio,omitempty"`
	WriteAmp                  string                        `json:"write_amp,omitempty"`
	Bins                      PairedReplayTokenBins         `json:"bins"`
	CheckpointCosts           []PC11ReferenceCheckpointCost `json:"checkpoint_costs"`
	StandingTierHits          int                           `json:"standing_tier_hits"`
	StandingTierOpportunities int                           `json:"standing_tier_opportunities"`
	HistoryTierHits           int                           `json:"history_tier_hits"`
	VolatileTailViolations    int                           `json:"volatile_tail_violations"`
	ExchangesEvaluated        int                           `json:"exchanges_evaluated"`
}

// PC11ReferenceAllowed summarizes the independently derived ceilings and floors
// for one cell.
type PC11ReferenceAllowed struct {
	TotalCeiling              *PairedReplayRational         `json:"total_ceiling"`
	CheckpointCeilings        []PC11ReferenceCheckpointCost `json:"checkpoint_ceilings"`
	ReadFloor                 string                        `json:"read_floor"`
	MaxWriteAmp               string                        `json:"max_write_amp"`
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

type pc11IndependentCellBudget struct {
	inputs              PC11ReferenceDerivationInputs
	checkpointSteps     []int
	checkpointCeilings  map[int]*big.Rat
	totalCeiling        *big.Rat
	minCoordReadFloor   *big.Rat
	maxWriteAmp         *big.Rat
	maxForegroundInput  int
	physicalResidualCap int
}

func pc11CheckpointStepsForWorkload(workload string) []int {
	switch workload {
	case "implementation_long", "restart_mid_session":
		return []int{1, 75, 150, 225, 300}
	case "review_short":
		return []int{1, 20, 40}
	case "worker_fanout":
		return []int{1, 2, 4}
	default:
		return []int{1}
	}
}

func pc11MinReadFloorForCell(workload, windowMode string) *big.Rat {
	switch windowMode {
	case "32k_auto":
		return big.NewRat(40, 100)
	case "32k_explicit":
		return big.NewRat(50, 100)
	default:
		if workload == "worker_fanout" {
			return big.NewRat(45, 100)
		}
		return big.NewRat(65, 100)
	}
}

func pc11MaxWriteAmpForWindow(windowMode string) *big.Rat {
	switch windowMode {
	case "32k_auto", "32k_explicit":
		return big.NewRat(8, 1)
	default:
		return big.NewRat(4, 1)
	}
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

func pc11ComputeBinsCostRat(bins promptcachesim.BillingBins, sched promptcachesim.PriceSchedule) (*big.Rat, error) {
	rep, err := promptcachesim.ComputeCost(bins, sched)
	if err != nil {
		return nil, err
	}
	if rep.Unpriced || rep.BaseEquivalent == nil {
		return nil, fmt.Errorf("price schedule %q is unpriced", sched.Name)
	}
	return new(big.Rat).Set(rep.BaseEquivalent), nil
}

// buildPC11IndependentCellBudget derives cumulative cost ceilings, read floor,
// and write amplification limits strictly from shipped YAML configs, PC03
// allowance manifests, workload script specs, and synthetic tariff — with ZERO
// dependence on observed candidate usage or historical baseline cost.
func buildPC11IndependentCellBudget(
	cfg ConfigBudgetSnapshot,
	manifest AllowanceManifest,
	routeKind, modelID string,
	sched promptcachesim.PriceSchedule,
) (pc11IndependentCellBudget, error) {
	wSpec, ok := independentReplayWorkloadSpec(manifest.WorkloadID)
	if !ok {
		return pc11IndependentCellBudget{}, fmt.Errorf("unsupported workload %q", manifest.WorkloadID)
	}
	coordAllow, ok := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		return pc11IndependentCellBudget{}, fmt.Errorf("manifest %s/%s missing coordinator allowance", manifest.WorkloadID, manifest.WindowCellID)
	}

	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	maxForeground := coordAllow.MaxInputTokensPerSend
	rootGuidanceTokens := min(manifest.Script.RootGuidanceBytes/4, cfg.AgentsMDInjectMaxBytes/4)
	coordStanding := min(
		cfg.CoordinatorTripartiteLimitBytes/4+cfg.CoordinatorToolsLimitBytes/4+cfg.CoordinatorInjectsLimitBytes/4+rootGuidanceTokens,
		maxForeground,
	)
	workerStanding := min(
		cfg.WorkerPersonaLimitBytes/4+cfg.WorkerToolsLimitBytes/4,
		maxForeground,
	)
	framingTokens := max(64, coordAllow.FramingAllowanceTokens)
	perTurnNew := cfg.ChunkTokenThreshold + framingTokens

	// Bound expected window-pressure contractions strictly from static window
	// capacity and workload call count (never from observed candidate turns).
	historyRoom := max(1, maxForeground-min(coordStanding, maxForeground/2))
	contractions := manifest.Script.FullReductionCount
	if totalGrowth := wSpec.coordCalls * perTurnNew; totalGrowth > historyRoom {
		contractions += totalGrowth / max(1, historyRoom/2)
	}
	contractionChunk := min(historyRoom, cfg.SummaryInputTokens)

	cpSteps := pc11CheckpointStepsForWorkload(manifest.WorkloadID)
	cpSet := make(map[int]bool, len(cpSteps))
	for _, s := range cpSteps {
		cpSet[s] = true
	}
	cpCeilings := make(map[int]*big.Rat, len(cpSteps))

	cum := new(big.Rat)
	addBins := func(bins promptcachesim.BillingBins) error {
		c, err := pc11ComputeBinsCostRat(bins, sched)
		if err != nil {
			return err
		}
		cum.Add(cum, c)
		return nil
	}

	contractionInterval := 0
	if contractions > 0 && wSpec.coordCalls > 1 {
		contractionInterval = max(1, wSpec.coordCalls/contractions)
	}

	for step := 1; step <= wSpec.coordCalls; step++ {
		if step == 1 {
			if err := addBins(pc11ColdStepBins(routeKind, coordStanding, perTurnNew, maxForeground)); err != nil {
				return pc11IndependentCellBudget{}, err
			}
		} else {
			prefix := min(coordStanding+(step-1)*perTurnNew, maxForeground)
			if err := addBins(pc11WarmStepBins(routeKind, prefix, perTurnNew, framingTokens)); err != nil {
				return pc11IndependentCellBudget{}, err
			}
			if contractionInterval > 0 && step%contractionInterval == 0 {
				if err := addBins(pc11ContractionBins(routeKind, contractionChunk)); err != nil {
					return pc11IndependentCellBudget{}, err
				}
			}
		}
		if cpSet[step] {
			cpCeilings[step] = new(big.Rat).Set(cum)
		}
	}

	// Independent worker stream allowance (each worker has 1 cold + remaining warm calls).
	if wSpec.workerCalls > 0 {
		workers := max(1, wSpec.workerJobsCompleted)
		for idx := 0; idx < wSpec.workerCalls; idx++ {
			if idx < workers {
				if err := addBins(pc11ColdStepBins(routeKind, workerStanding, perTurnNew, maxForeground)); err != nil {
					return pc11IndependentCellBudget{}, err
				}
			} else {
				prefix := min(workerStanding+perTurnNew, maxForeground)
				if err := addBins(pc11WarmStepBins(routeKind, prefix, perTurnNew, framingTokens)); err != nil {
					return pc11IndependentCellBudget{}, err
				}
			}
		}
	}

	// Independent utility/helper call allowance (session_title, compaction, briefings, warm seed).
	utilityCalls := max(wSpec.minUtilityCalls, 1+manifest.Script.FullReductionCount+manifest.Script.LateEnrichmentCount+manifest.Script.WarmPredictionCount+wSpec.workerJobsCompleted)
	utilityTokens := min(cfg.SummaryInputTokens, physicalResidual)
	for i := 0; i < utilityCalls; i++ {
		if err := addBins(promptcachesim.BillingBins{
			TotalInput: utilityTokens,
			Uncached:   utilityTokens,
		}); err != nil {
			return pc11IndependentCellBudget{}, err
		}
	}

	inputs := PC11ReferenceDerivationInputs{
		Workload:                    manifest.WorkloadID,
		WindowMode:                  manifest.WindowCellID,
		Route:                       routeKind,
		Model:                       modelID,
		TariffName:                  sched.Name,
		PhysicalWindowTokens:        manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens:   manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:    maxForeground,
		CoordStandingCapTokens:      coordStanding,
		WorkerStandingCapTokens:     workerStanding,
		PerTurnNewTokensAllowance:   perTurnNew,
		FramingAllowanceTokens:      framingTokens,
		SummaryInputAllowanceTokens: cfg.SummaryInputTokens,
		ExpectedCoordCalls:          wSpec.coordCalls,
		ExpectedWorkerCalls:         wSpec.workerCalls,
		ExpectedMinUtilityCalls:     wSpec.minUtilityCalls,
		AllowedContractionEvents:    contractions,
	}

	return pc11IndependentCellBudget{
		inputs:              inputs,
		checkpointSteps:     cpSteps,
		checkpointCeilings:  cpCeilings,
		totalCeiling:        new(big.Rat).Set(cum),
		minCoordReadFloor:   pc11MinReadFloorForCell(manifest.WorkloadID, manifest.WindowCellID),
		maxWriteAmp:         pc11MaxWriteAmpForWindow(manifest.WindowCellID),
		maxForegroundInput:  maxForeground,
		physicalResidualCap: physicalResidual,
	}, nil
}

func pc11ColdStepBins(routeKind string, standing, newTokens, capTokens int) promptcachesim.BillingBins {
	total := min(standing+newTokens, capTokens)
	if routeKind == "direct_claude" {
		standPart := min(standing, total)
		tailPart := max(0, total-standPart)
		return promptcachesim.BillingBins{
			TotalInput: total,
			WriteByTTL: map[time.Duration]int{time.Hour: standPart},
			Uncached:   tailPart,
		}
	}
	return promptcachesim.BillingBins{
		TotalInput: total,
		Uncached:   total,
	}
}

func pc11WarmStepBins(routeKind string, prefixRead, newTokens, framingTokens int) promptcachesim.BillingBins {
	if routeKind == "direct_claude" {
		return promptcachesim.BillingBins{
			TotalInput: prefixRead + newTokens + framingTokens,
			Read:       prefixRead,
			WriteByTTL: map[time.Duration]int{5 * time.Minute: newTokens},
			Uncached:   framingTokens,
		}
	}
	return promptcachesim.BillingBins{
		TotalInput: prefixRead + newTokens,
		Read:       prefixRead,
		Uncached:   newTokens,
	}
}

func pc11ContractionBins(routeKind string, rewriteTokens int) promptcachesim.BillingBins {
	if routeKind == "direct_claude" {
		return promptcachesim.BillingBins{
			TotalInput: rewriteTokens,
			WriteByTTL: map[time.Duration]int{5 * time.Minute: rewriteTokens},
		}
	}
	return promptcachesim.BillingBins{
		TotalInput: rewriteTokens,
		Uncached:   rewriteTokens,
	}
}

func evaluatePC11ReferenceCeilingCell(
	receipt PairedCaptureReceipt,
	winSpec host48WindowSpec,
	routeKind string,
	cfg ConfigBudgetSnapshot,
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
			CellID: cellID, StepIndex: 0, Metric: "allowance_manifest",
			Observed: "missing", Allowed: "present", PrimaryCause: "missing_manifest", Detail: err.Error(),
		})
		return report
	}

	budget, err := buildPC11IndependentCellBudget(cfg, manifest, routeKind, modelID, sched)
	if err != nil {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Metric: "reference_budget",
			Observed: "error", Allowed: "valid", PrimaryCause: "budget_derivation_failed", Detail: err.Error(),
		})
		return report
	}

	report.Allowed = buildPC11ReferenceAllowed(budget)

	requireExplicitCap := workload == "implementation_long" && winSpec.ID == "1m_explicit"
	for _, r := range validateReplaySummaryAgainstExpectedCell("candidate", receipt.Summary, cellID, workload, winSpec, routeKind, requireExplicitCap) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Metric: "cell_summary",
			Observed: r, Allowed: "valid_cell_metadata", PrimaryCause: "cell_summary_mismatch", Detail: r,
		})
	}
	for _, r := range validateReplayIndependentWorkloadCounts("candidate", workload, receipt) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Metric: "workload_counts",
			Observed: r, Allowed: "independent_workload_script", PrimaryCause: "workload_count_mismatch", Detail: r,
		})
	}
	if isSummaryContaminated(receipt.Summary) {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: cellID, StepIndex: 0, Metric: "egress_isolation",
			Observed: fmt.Sprintf("blocked=%d", receipt.Summary.PostBootBlocked), Allowed: "0",
			PrimaryCause: "non_loopback_egress_detected", Detail: "candidate receipt recorded blocked non-loopback egress",
		})
	}

	replayAndCheckPC11ReferenceCell(&report, receipt, profile, counter, budget)
	report.Passed = len(report.Violations) == 0
	return report
}

func buildPC11ReferenceAllowed(budget pc11IndependentCellBudget) PC11ReferenceAllowed {
	cpAllowed := make([]PC11ReferenceCheckpointCost, 0, len(budget.checkpointSteps)+1)
	for _, s := range budget.checkpointSteps {
		cpAllowed = append(cpAllowed, PC11ReferenceCheckpointCost{
			Checkpoint: fmt.Sprintf("coord_%d", s),
			StepIndex:  s,
			Cost:       encodeReplayRational(budget.checkpointCeilings[s], 4),
		})
	}
	cpAllowed = append(cpAllowed, PC11ReferenceCheckpointCost{
		Checkpoint: "final",
		StepIndex:  budget.inputs.ExpectedCoordCalls,
		Cost:       encodeReplayRational(budget.totalCeiling, 4),
	})
	return PC11ReferenceAllowed{
		TotalCeiling:              encodeReplayRational(budget.totalCeiling, 4),
		CheckpointCeilings:        cpAllowed,
		ReadFloor:                 formatRatFloat(budget.minCoordReadFloor),
		MaxWriteAmp:               formatRatFloat(budget.maxWriteAmp),
		MaxVolatileTailViolations: 0,
		MaxForegroundInputTokens:  budget.maxForegroundInput,
		DerivationInputs:          budget.inputs,
	}
}

type pc11ReplayAcc struct {
	aggBins            promptcachesim.BillingBins
	cumCost            *big.Rat
	prevTotalInput     int
	prevCoordInput     int
	allReadNum         int
	allReadDen         int
	coordReadNum       int
	coordReadDen       int
	writeAmpNum        int
	writeAmpDen        int
	coordStep          int
	standingHits       int
	standingOpps       int
	historyHits        int
	volatileViolations int
	cpObserved         []PC11ReferenceCheckpointCost
}

func recordPC11CoordinatorStep(
	report *PC11ReferenceCeilingCellReport,
	acc *pc11ReplayAcc,
	bins promptcachesim.BillingBins,
	budget pc11IndependentCellBudget,
) {
	acc.coordStep++
	if acc.coordStep >= 2 && acc.prevCoordInput > 0 {
		acc.standingOpps++
		acc.coordReadNum += bins.Read
		acc.coordReadDen += acc.prevCoordInput
		if bins.Read > 0 {
			acc.standingHits++
			if bins.Read > budget.inputs.CoordStandingCapTokens/2 {
				acc.historyHits++
			}
		} else if report.Route == "direct_claude" {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: acc.coordStep, Metric: "standing_tier_hit",
				Observed: "0", Allowed: ">0", PrimaryCause: "standing_tier_miss",
				Detail: fmt.Sprintf("warm coordinator step %d recorded 0 cached read tokens on direct_claude", acc.coordStep),
			})
		}
		if growth := bins.TotalInput - acc.prevCoordInput; growth > 0 {
			acc.writeAmpNum += bins.TotalWrites()
			acc.writeAmpDen += growth
		}
	}
	acc.prevCoordInput = bins.TotalInput

	if allowedCP, isCP := budget.checkpointCeilings[acc.coordStep]; isCP {
		acc.cpObserved = append(acc.cpObserved, PC11ReferenceCheckpointCost{
			Checkpoint: fmt.Sprintf("coord_%d", acc.coordStep),
			StepIndex:  acc.coordStep,
			Cost:       encodeReplayRational(acc.cumCost, 4),
		})
		if acc.cumCost.Cmp(allowedCP) > 0 {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: acc.coordStep, Metric: "cumulative_cost_ceiling",
				Observed: formatRatFloat(acc.cumCost), Allowed: formatRatFloat(allowedCP),
				PrimaryCause: "cumulative_cost_exceeded",
				Detail:       fmt.Sprintf("checkpoint coord_%d cumulative cost %s exceeded independent ceiling %s", acc.coordStep, formatRatFloat(acc.cumCost), formatRatFloat(allowedCP)),
			})
		}
	}
}

func replayAndCheckPC11ReferenceCell(
	report *PC11ReferenceCeilingCellReport,
	receipt PairedCaptureReceipt,
	profile promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
	budget pc11IndependentCellBudget,
) {
	clock := promptcachesim.NewFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sim := promptcachesim.NewSimulator(clock)

	acc := &pc11ReplayAcc{
		aggBins:    promptcachesim.BillingBins{WriteByTTL: make(map[time.Duration]int)},
		cumCost:    new(big.Rat),
		cpObserved: make([]PC11ReferenceCheckpointCost, 0, len(budget.checkpointSteps)+1),
	}
	var prevTS time.Time

	for i, ex := range receipt.Exchanges {
		stepNum := i + 1
		reqTime, envReasons := validateExchangeEnvelope(i, ex, receipt.Summary, profile, prevTS, clock.Now())
		for _, r := range envReasons {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Metric: "exchange_envelope",
				Observed: r, Allowed: "valid_envelope", PrimaryCause: "envelope_integrity_violation", Detail: r,
			})
		}
		if !reqTime.IsZero() && (prevTS.IsZero() || !reqTime.Before(prevTS)) && len(envReasons) == 0 {
			prevTS = reqTime
		}

		parsed, err := parsePairedExchangeWire(ex, profile, counter)
		if err != nil {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Metric: "wire_parse",
				Observed: err.Error(), Allowed: "valid_wire_json", PrimaryCause: "wire_parse_error", Detail: err.Error(),
			})
			continue
		}
		for _, v := range parsed.Violations {
			if v.Code == "marker_covers_volatile_tail" {
				acc.volatileViolations++
				report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
					CellID: report.CellID, StepIndex: stepNum, Metric: "volatile_tail_marker",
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
				CellID: report.CellID, StepIndex: stepNum, Metric: "simulator_replay",
				Observed: err.Error(), Allowed: "ok", PrimaryCause: "simulate_error", Detail: err.Error(),
			})
			continue
		}
		if err := simRes.Bins.VerifyConservation(); err != nil {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Metric: "billing_conservation",
				Observed: err.Error(), Allowed: "exact_conservation", PrimaryCause: "billing_conservation_violated", Detail: err.Error(),
			})
		}

		report.Observed.ExchangesEvaluated++
		acc.aggBins.TotalInput += simRes.Bins.TotalInput
		acc.aggBins.Read += simRes.Bins.Read
		acc.aggBins.Uncached += simRes.Bins.Uncached
		for ttl, n := range simRes.Bins.WriteByTTL {
			acc.aggBins.WriteByTTL[ttl] += n
		}
		if !simRes.Cost.Unpriced && simRes.Cost.BaseEquivalent != nil {
			acc.cumCost.Add(acc.cumCost, simRes.Cost.BaseEquivalent)
		}

		inputLimit := budget.physicalResidualCap
		if ex.Producer == string(modelcall.ProducerCoordinator) || ex.Producer == string(modelcall.ProducerWorker) {
			inputLimit = budget.maxForegroundInput
		}
		if simRes.Bins.TotalInput > inputLimit {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: stepNum, Metric: "request_input_tokens",
				Observed: fmt.Sprintf("%d", simRes.Bins.TotalInput), Allowed: fmt.Sprintf("%d", inputLimit),
				PrimaryCause: "request_input_exceeded",
				Detail:       fmt.Sprintf("producer %s input %d exceeded independent allowance %d", ex.Producer, simRes.Bins.TotalInput, inputLimit),
			})
		}

		if i > 0 && acc.prevTotalInput > 0 {
			acc.allReadNum += simRes.Bins.Read
			acc.allReadDen += acc.prevTotalInput
		}
		acc.prevTotalInput = simRes.Bins.TotalInput

		if ex.Producer == string(modelcall.ProducerCoordinator) {
			recordPC11CoordinatorStep(report, acc, simRes.Bins, budget)
		}
		clock.Advance(2 * time.Second)
	}

	finalizePC11ReferenceObserved(report, budget, acc)
}

func finalizePC11ReferenceObserved(
	report *PC11ReferenceCeilingCellReport,
	budget pc11IndependentCellBudget,
	acc *pc11ReplayAcc,
) {
	acc.cpObserved = append(acc.cpObserved, PC11ReferenceCheckpointCost{
		Checkpoint: "final",
		StepIndex:  acc.coordStep,
		Cost:       encodeReplayRational(acc.cumCost, 4),
	})
	if acc.cumCost.Cmp(budget.totalCeiling) > 0 {
		report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
			CellID: report.CellID, StepIndex: acc.coordStep, Metric: "cumulative_cost_ceiling",
			Observed: formatRatFloat(acc.cumCost), Allowed: formatRatFloat(budget.totalCeiling),
			PrimaryCause: "cumulative_cost_exceeded",
			Detail:       fmt.Sprintf("final cumulative cost %s exceeded independent ceiling %s", formatRatFloat(acc.cumCost), formatRatFloat(budget.totalCeiling)),
		})
	}

	var allReadRat, coordReadRat, writeAmpRat *big.Rat
	if acc.allReadDen > 0 {
		allReadRat = big.NewRat(int64(acc.allReadNum), int64(acc.allReadDen))
	}
	if acc.coordReadDen > 0 {
		coordReadRat = big.NewRat(int64(acc.coordReadNum), int64(acc.coordReadDen))
		if coordReadRat.Cmp(budget.minCoordReadFloor) < 0 {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: acc.coordStep, Metric: "read_floor",
				Observed: formatRatFloat(coordReadRat), Allowed: formatRatFloat(budget.minCoordReadFloor),
				PrimaryCause: "read_floor_missed",
				Detail:       fmt.Sprintf("coordinator warm read ratio %s (%d/%d) below independent floor %s", formatRatFloat(coordReadRat), acc.coordReadNum, acc.coordReadDen, formatRatFloat(budget.minCoordReadFloor)),
			})
		}
	}
	if acc.writeAmpDen > 0 {
		writeAmpRat = big.NewRat(int64(acc.writeAmpNum), int64(acc.writeAmpDen))
		if writeAmpRat.Cmp(budget.maxWriteAmp) > 0 {
			report.Violations = append(report.Violations, PC11ReferenceCeilingViolation{
				CellID: report.CellID, StepIndex: acc.coordStep, Metric: "write_amplification",
				Observed: formatRatFloat(writeAmpRat), Allowed: formatRatFloat(budget.maxWriteAmp),
				PrimaryCause: "physical_amplification_exceeded",
				Detail:       fmt.Sprintf("warm coordinator write amplification %s (%d/%d) exceeded independent ceiling %s", formatRatFloat(writeAmpRat), acc.writeAmpNum, acc.writeAmpDen, formatRatFloat(budget.maxWriteAmp)),
			})
		}
	}

	writeByTTL := make(map[string]int, len(acc.aggBins.WriteByTTL))
	for ttl, n := range acc.aggBins.WriteByTTL {
		if n > 0 {
			writeByTTL[ttl.String()] = n
		}
	}
	report.Observed = PC11ReferenceObserved{
		TotalCost:                encodeReplayRational(acc.cumCost, 4),
		ReadRatio:                formatRatFloat(allReadRat),
		CoordinatorWarmReadRatio: formatRatFloat(coordReadRat),
		WriteAmp:                 formatRatFloat(writeAmpRat),
		Bins: PairedReplayTokenBins{
			TotalInput: acc.aggBins.TotalInput,
			Read:       acc.aggBins.Read,
			WriteTotal: acc.aggBins.TotalWrites(),
			WriteByTTL: writeByTTL,
			Uncached:   acc.aggBins.Uncached,
		},
		CheckpointCosts:           acc.cpObserved,
		StandingTierHits:          acc.standingHits,
		StandingTierOpportunities: acc.standingOpps,
		HistoryTierHits:           acc.historyHits,
		VolatileTailViolations:    acc.volatileViolations,
		ExchangesEvaluated:        report.Observed.ExchangesEvaluated,
	}
}

// TestPC11IndependentReferenceCeilingsFromEnv replays all 48 candidate JSONL
// captures from PW_PAIRED_CANDIDATE_DIR against independent PC03 YAML-derived
// ceilings, read floors, and write amplification bounds. When the env var is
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

	// Scan directory for duplicate or unexpected JSONL captures by CellID.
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
							CellID: cellID, StepIndex: 0, Metric: "candidate_capture",
							Observed: "missing_or_unreadable", Allowed: "present",
							PrimaryCause: "missing_candidate_cell", Detail: loadErr.Error(),
						}},
					}
					report.Cells = append(report.Cells, cellRep)
					report.FailedCells++
					failedSummaries = append(failedSummaries, fmt.Sprintf("%s: %s", cellID, loadErr.Error()))
					continue
				}
				cellRep := evaluatePC11ReferenceCeilingCell(receipt, winSpec, routeKind, cfg, manifests, sched, counter)
				report.Cells = append(report.Cells, cellRep)
				if cellRep.Passed {
					report.PassedCells++
				} else {
					report.FailedCells++
					for _, v := range cellRep.Violations {
						failedSummaries = append(failedSummaries, fmt.Sprintf("%s step=%d metric=%s cause=%s observed=%s allowed=%s (%s)",
							v.CellID, v.StepIndex, v.Metric, v.PrimaryCause, v.Observed, v.Allowed, v.Detail))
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

func makeSyntheticPassingReviewShortReceipt(
	t *testing.T,
	winSpec host48WindowSpec,
	routeKind string,
	mutateStanding func(coordStep int, standing string) string,
	extraTail func(coordStep int) string,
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
		if mutateStanding != nil {
			standing = mutateStanding(step, standing)
		}
		tail := fmt.Sprintf("tail-%03d", step)
		if extraTail != nil {
			tail += " " + extraTail(step)
		}
		body := buildAnthropicWireJSONForModel(t, modelID, standing, history, tail, false)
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

// TestPC11IndependentReferenceCeilingMutationRejected verifies that a clean
// synthetic receipt passes the independent reference ceiling gate, and that
// both cumulative cost overages and dropped read hits are rejected with exact
// step and metric localization.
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

	control := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", nil, nil)
	controlRep := evaluatePC11ReferenceCeilingCell(control, winSpec, "direct_claude", cfg, manifests, sched, counter)
	if !controlRep.Passed || len(controlRep.Violations) != 0 {
		t.Fatalf("clean synthetic control receipt failed reference ceiling gate: %+v", controlRep.Violations)
	}

	t.Run("cumulative_cost_ceiling_overage", func(t *testing.T) {
		bloat := strings.Repeat("uncached_tail_overage ", 3200) // ~17,600 uncached tokens per step
		mutated := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", nil, func(step int) string {
			if step <= 20 {
				return bloat
			}
			return ""
		})
		rep := evaluatePC11ReferenceCeilingCell(mutated, winSpec, "direct_claude", cfg, manifests, sched, counter)
		if rep.Passed {
			t.Fatalf("expected cumulative cost overage to fail gate (observed=%+v allowed=%+v)",
				rep.Observed.TotalCost, rep.Allowed.TotalCeiling)
		}
		found := false
		for _, v := range rep.Violations {
			if v.Metric == "cumulative_cost_ceiling" && v.StepIndex == 20 && v.PrimaryCause == "cumulative_cost_exceeded" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected localized cumulative_cost_ceiling violation at step 20, got %+v", rep.Violations)
		}
	})

	t.Run("read_floor_violation", func(t *testing.T) {
		mutated := makeSyntheticPassingReviewShortReceipt(t, winSpec, "direct_claude", func(step int, standing string) string {
			return fmt.Sprintf("busted-standing-%03d %s", step, standing)
		}, nil)
		rep := evaluatePC11ReferenceCeilingCell(mutated, winSpec, "direct_claude", cfg, manifests, sched, counter)
		if rep.Passed {
			t.Fatalf("expected dropped read hits to fail gate (observed_read_ratio=%s floor=%s)",
				rep.Observed.CoordinatorWarmReadRatio, rep.Allowed.ReadFloor)
		}
		foundReadFloor := false
		for _, v := range rep.Violations {
			if v.Metric == "read_floor" && v.PrimaryCause == "read_floor_missed" && v.CellID == rep.CellID {
				foundReadFloor = true
				break
			}
		}
		if !foundReadFloor {
			t.Fatalf("expected localized read_floor violation, got %+v", rep.Violations)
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
