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

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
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

// pc11ScriptedStepSpec defines one independently scripted exchange's upper
// allowances and minimum stable content — NEVER derived from candidate wire
// bodies or observed prefix mismatches.
type pc11ScriptedStepSpec struct {
	producer                      modelcall.SessionProducerKind
	occurrenceIndex               int // 1-based within producer (or within worker session)
	workerOrdinal                 int // 1..3 for worker_fanout workers; 0 otherwise
	streamKey                     string
	checkpoint                    string
	standingWriteCapTokens        int
	minStableStandingTokens       int
	newHistoryCapTokens           int
	newHistoryBindingTokens       int
	newHistoryFitBindingTokens    int
	minStableHistoryPerTurn       int
	volatileTailTokens            int  // Decision 001 uncached volatile tail content (separate from framing)
	framingAllowanceTokens        int  // wire framing/envelope allowance (no double-counting with volatile tail)
	authorizedStandingTransition  bool // Decision 003 warm standing key change
	authorizedCut                 bool
	retainedCapAfterCut           int
	retainedMinAfterCut           int
	expectedLeadingOmissionNotice string // host-rendered pre-opener [1..chrome] notice on authorized cut
	stepGap                       time.Duration
}

// pc11ScriptedWorkloadPlan is a 100% candidate-independent scripted plan for
// one cell. Built strictly from shipped repo/fixture sources and YAML budgets,
// so the same script always produces bit-for-bit identical reference ceilings.
type pc11ScriptedWorkloadPlan struct {
	inputs                 PC11ReferenceDerivationInputs
	authorizedCutCount     int
	firstAuthorizedCutStep int
	authorizedCutSteps     []PC11AuthorizedCutStep
	steps                  []pc11ScriptedStepSpec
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


// buildPC11ScriptedWorkloadPlanFromManifest derives a 100% candidate-independent
// scripted workload plan strictly from shipped repo/fixture sources, YAML
// configs, AllowanceManifest, window spec, and producer script definitions.
// It NEVER inspects candidate captures or measured candidate lengths.
func buildPC11ScriptedWorkloadPlanFromManifest(
	workload string,
	winSpec host48WindowSpec,
	routeKind, modelID string,
	cfg ConfigBudgetSnapshot,
	manifest AllowanceManifest,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
) (pc11ScriptedWorkloadPlan, error) {
	wSpec, ok := independentReplayWorkloadSpec(workload)
	if !ok {
		return pc11ScriptedWorkloadPlan{}, fmt.Errorf("unsupported workload %q", workload)
	}
	coordAllow, ok := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		return pc11ScriptedWorkloadPlan{}, fmt.Errorf("manifest %s/%s missing coordinator allowance", workload, winSpec.ID)
	}

	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	if err != nil {
		return pc11ScriptedWorkloadPlan{}, err
	}
	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	// Keep the two distinct limits explicit:
	//   - maxForeground: allowance_manifest.go static foreground capacity cap (maxIn).
	//   - configuredHardCeiling: live_budget.go:161 + NormalizeConfig 85% ceiling
	//     (cfg.HardCeilingTokens used by request_fit.go:119, compaction.go:63,
	//     and working_set.go:24-34 before output-reserve shrinkage).
	maxForeground := coordAllow.MaxInputTokensPerSend
	configuredHardCeiling := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
	framingAllowance := max(64, coordAllow.FramingAllowanceTokens)
	hardCeiling := configuredHardCeiling
	// Row-count compaction bound from canonicalTailBounds (canonical_window.go:21):
	// min(MaxCompactionRows, max(UncompactedLimit, ModelContextWindow/512)), where
	// ApplyLiveBudget sets ModelContextWindow to EffectiveLiveBudgetTokens (compaction.yaml:5).
	maxLiveRows := min(messageview.MaxCompactionRows, max(history.UncompactedLimit, manifest.Window.EffectiveLiveBudgetTokens/512))
	targetTokens := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.targetTokensPct / 100
	wsAllocRows, wsAllocTokens := pc11ActiveWorkingSetAlloc(manifest.Window.EffectiveLiveBudgetTokens, hardCeiling, targetTokens)

	src, err := measurePC11ExecutableScriptedSources(workload, winSpec.ID, routeKind, cfg, profile, counter)
	if err != nil {
		return pc11ScriptedWorkloadPlan{}, err
	}
	// Resolve the fixture provider usage counter (host_48cell_matrix_test.go:828)
	// independently of the caller's billing counter so reported-usage calibration
	// matches the loopback provider on both routes AND cannot shift when simulator
	// billing units change.
	providerCounter := pc11ProviderUsageCounter()
	providerSrc := src
	if providerCounter.Identity != counter.Identity {
		providerSrc, err = measurePC11ExecutableScriptedSources(workload, winSpec.ID, routeKind, cfg, profile, providerCounter)
		if err != nil {
			return pc11ScriptedWorkloadPlan{}, err
		}
	}

	rootGuidanceCap := min(manifest.Script.RootGuidanceBytes/4, cfg.AgentsMDInjectMaxBytes/4)
	coordStandingCap := min(coordAllow.InstructionAllowanceTokens+rootGuidanceCap, maxForeground)
	workerStandingCap := min(cfg.WorkerPersonaLimitBytes/4+cfg.WorkerToolsLimitBytes/4, maxForeground)
	coordStandingMin := min(src.coordStandingMin, coordStandingCap)
	workerStandingMin := min(src.workerStandingMin, workerStandingCap)
	coordStandingDriver := min(src.coordStandingDriver, maxForeground)
	titleCap := min(1024, physicalResidual)

	inputs := PC11ReferenceDerivationInputs{
		Workload:                     workload,
		WindowMode:                   winSpec.ID,
		Route:                        routeKind,
		Model:                        modelID,
		TariffName:                   sched.Name,
		PhysicalWindowTokens:         manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens:    manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:     maxForeground,
		PhysicalResidualTokens:       physicalResidual,
		FramingAllowanceTokens:       framingAllowance,
		ScriptedStandingTokens:       coordStandingDriver,
		ScriptedStandingDriverTokens: coordStandingDriver,
		ScriptedVolatileTailTokens:   src.volatileTailBase + src.turnStatePending,
		MaxLiveHistoryRows:           maxLiveRows,
		MinEligiblePrefixTokens:      profile.Bounds.MinEligible,
		ExpectedCoordCalls:           wSpec.coordCalls,
		ExpectedWorkerCalls:          wSpec.workerCalls,
		ExpectedMinUtilityCalls:      wSpec.minUtilityCalls,
	}

	steps := make([]pc11ScriptedStepSpec, 0, wSpec.coordCalls+wSpec.workerCalls+wSpec.minUtilityCalls)
	steps = append(steps, pc11ScriptedStepSpec{
		producer:               modelcall.ProducerSessionTitle,
		occurrenceIndex:        1,
		streamKey:              "session_title|1",
		framingAllowanceTokens: titleCap,
		stepGap:                2 * time.Second,
	})

	var histTurns []pc11HistTurn
	curHistDriver := 0
	curHistCap := 0
	curHistMin := 0
	curRows := 0
	// SeedProgress on implementation_long (host_48cell_matrix_test.go:1075, harness.go:305-311)
	// persists 2 canonical transcript-chrome rows before the opening user prompt (ord 3):
	//   - ord 1: MessageKindWorkflowBoundary (event="started", Visibility: internal) via
	//     EnsureSessionWorkflow (workflow/ambient.go:34-68) -> admission.go:262 -> StartBoundaryMessages.
	//   - ord 2: MessageKindProgressUpdate (initial=true, Visibility: transcript) via
	//     update_progress -> progress/sql_transition.go:46,88 -> progress/transcript.go:5-26.
	// readBoundedSuffix (compaction.go:167, canonical_window.go:181) counts both rows toward
	// bounds.maxRows before FilterPromptHistory (message_transcript.go:260) removes them.
	workflowBoundaryChromeRows := wSpec.workflowBoundaryChromeRows
	wsStart := 0
	heldWorkOrd := 0 // cutoffTracker.heldWorkingSet (stable_cutoff.go:271-272,286)
	wsStartOrd := 0
	cutCount := 0
	firstCutStep := 0
	var cutSteps []PC11AuthorizedCutStep
	// Instruction pin budget matching promptassembly.MarkContextPins (compaction.go:63,
	// assembly.go:87-117): all user instruction messages fitting within this budget
	// stay ContextPinned across turns (including both Boot 1 opener and Boot 2 prompt).
	instructionPinBudget := min(8192, max(256, hardCeiling/5))
	trimNoticeTokens := tokenest.EstimateDefault(guidance.ContextTrimNotice)
	heldFitStart := 0
	attemptSuppressedOrd := 0
	viewCoveredThroughOrd := 0
	nextOrd := 1 + workflowBoundaryChromeRows
	var priorContinuation *messageview.Continuation
	prevReportedPrompt := 0
	prevTranscriptEst := 0

	for step := 1; step <= wSpec.coordCalls; step++ {
		stepNewCap, stepNewMin := pc11ScriptedCoordinatorTurnTokens(workload, step, wSpec.coordCalls, src.occ)
		stepNewProviderCap := stepNewCap
		if providerCounter.Identity != counter.Identity {
			stepNewProviderCap, _ = pc11ScriptedCoordinatorTurnTokens(workload, step, wSpec.coordCalls, providerSrc.occ)
		}
		stepNewBinding := pc11ScriptedCoordinatorTurnBindingTokens(workload, step, wSpec.coordCalls, src.hostEstOcc)
		stepNewFitBinding := pc11ScriptedCoordinatorTurnFitBindingTokens(workload, step, wSpec.coordCalls, src.hostEstOcc)
		stepModIdx := 0
		stepReadIdx := 0
		stepReadBodyBytes := 0
		if callID, relPath, modIdx, readIdx, isRead := pc11ScriptedModReadParams(workload, step, wSpec.coordCalls); isRead {
			rMin, rCap, rBind, rFitBind, rBodyBytes, rErr := pc11MeasureModReadStep(
				workload, winSpec.ID, callID, relPath, modIdx, readIdx, cfg.ChunkTokenThreshold, counter,
			)
			if rErr != nil {
				return pc11ScriptedWorkloadPlan{}, rErr
			}
			stepNewMin, stepNewCap, stepNewBinding, stepNewFitBinding, stepReadBodyBytes = rMin, rCap, rBind, rFitBind, rBodyBytes
			stepNewProviderCap = rCap
			if providerCounter.Identity != counter.Identity {
				_, pCap, _, _, _, pErr := pc11MeasureModReadStep(
					workload, winSpec.ID, callID, relPath, modIdx, readIdx, cfg.ChunkTokenThreshold, providerCounter,
				)
				if pErr != nil {
					return pc11ScriptedWorkloadPlan{}, pErr
				}
				stepNewProviderCap = pCap
			}
			stepModIdx = modIdx
			stepReadIdx = readIdx
		}
		stepRows := pc11ScriptedStepInputRows(workload, step)
		stepBindingBytes := pc11ScriptedCoordinatorTurnBindingBytes(workload, winSpec.ID, step, wSpec.coordCalls, stepModIdx, stepReadBodyBytes, src.occ)
		if workload == "restart_mid_session" && step == 151 {
			// Boot 2 starts a new human submission, closing Boot 1's active working set
			// and resetting in-memory cutoffTracker and calibration state.
			remainingPin := instructionPinBudget - src.occ.restartBoot2PromptTok
			for i := len(histTurns) - 1; i >= 0; i-- {
				if !histTurns[i].isProtectedIntent {
					continue
				}
				if histTurns[i].driverTokens() <= remainingPin {
					remainingPin -= histTurns[i].driverTokens()
				} else {
					histTurns[i].isProtectedIntent = false
				}
			}
			wsStart = len(histTurns)
			heldWorkOrd = 0
			wsStartOrd = 0
			heldFitStart = 0
			attemptSuppressedOrd = 0
			prevReportedPrompt = 0
			prevTranscriptEst = 0
		} else if len(histTurns) > 1 {
			// compaction.go:57-61,322 (loadCompactionPage): BG_PAGE seeds originals
			// from current view.Messages up to effective coverage plus newer rows
			// (histTurns), reading cutoffTracker.heldWorkingSet without mutating st.work.
			wsStartOrd = pc11ResolveWorkingSetStartOrd(histTurns, heldWorkOrd, nextOrd, stepRows, stepNewBinding, stepBindingBytes, wsAllocRows, wsAllocTokens)
			wsStart = pc11MapWorkingSetIndex(histTurns, wsStartOrd)
		}
		stepStandingMin := coordStandingMin
		stepTurnState, fitStepTurnState, provStepTurnState := pc11StepTurnStateTokens(workload, step, wSpec.coordCalls, src, providerSrc)
		stepVolatile := src.volatileTailBase + stepTurnState
		fitStepVolatile := src.fitVolatileTailBase + fitStepTurnState
		providerStandingDriver := min(providerSrc.coordStandingDriver, maxForeground)
		providerStepVolatile := providerSrc.volatileTailBase + provStepTurnState
		if workload == "worker_fanout" {
			switch step {
			case 2:
				stepVolatile = src.volatileTailFanoutP2 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP2 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase2Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP2 + provStepTurnState
			case 3:
				stepStandingMin = min(src.fanoutPhase3Min, coordStandingCap)
				stepVolatile = src.volatileTailWorkers + stepTurnState
				fitStepVolatile = src.fitVolatileTailWorkers + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase3Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailWorkers + provStepTurnState
			case 4:
				// coordinator-flow.yaml:40-44: once the 3 workers deliver results with
				// manifest_bound_surface absent, host policy routes step 4 to
				// implement_overlay_promote (26 floor tools).
				stepStandingMin = min(src.fanoutPhase4Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP4 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP4 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase4Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP4 + provStepTurnState
			case 5:
				// coordinator-flow.yaml:89-93 + batch_facts.go:13-18: after step 4's
				// update_progress(p1=done, acknowledge_results=[...]), BatchReadyForSynthesis
				// becomes true and host policy requires transitioning to implement_synthesis
				// (which omits `task`, so turn_orientation.go:80-88 omits spawnInjectTok).
				stepStandingMin = min(src.fanoutPhase5Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP5 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP5 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase5Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP5 + provStepTurnState
			default:
			}
		}

		// Each worker_fanout coordinator step transitions surface/tools by host policy:
		// step 2: request_tools("task") adds task to implement_investigate;
		// step 3: workers_in_flight > 0 -> implement_park (coordinator-flow.yaml:80);
		// step 4: workers_delivered > 0 -> implement_overlay_promote (coordinator-flow.yaml:40-44);
		// step 5: BatchReadyForSynthesis -> implement_synthesis (coordinator-flow.yaml:89-93).
		authorizedStanding := workload == "worker_fanout" && (step == 2 || step == 3 || step == 4 || step == 5)
		// Foreground fit measures projection.frame (standing prompt + pre-history
		// AGENTS.md + volatile tail + modelcall/request_budget.go:61-65 fit tool estimate)
		// using host tokenest.EstimateDefault (strictly independent of billing counter)
		// on BOTH routes (request_fit.go:131-133).
		fitFrameInput := min(src.fitStandingPromptOnly+src.fitPreHistoryAgentsMD+src.coordFitToolsOnly, maxForeground) + fitStepVolatile
		if workload == "worker_fanout" {
			switch step {
			case 2:
				fitFrameInput = min(src.fitFanoutPhase2Driver, maxForeground) + fitStepVolatile
			case 3:
				fitFrameInput = min(src.fitFanoutPhase3Driver, maxForeground) + fitStepVolatile
			case 4:
				fitFrameInput = min(src.fitFanoutPhase4Driver, maxForeground) + fitStepVolatile
			case 5:
				fitFrameInput = min(src.fitFanoutPhase5Driver, maxForeground) + fitStepVolatile
			default:
			}
		}
		calibratedActive := step > 1 && !(workload == "restart_mid_session" && step == 151)
		// Host per-call chronology (verified against projection.go + compaction.go +
		// stream.go:424): after call step-1 finishes, OBSERVE_TOKENS(step-1) records
		// (prevReportedPrompt, prevTranscriptEst), tool execution persists call step-1's
		// rows (stepNewBinding, stepRows), and Schedule -> BG_PAGE evaluates durable
		// SQLite history (workingTokens = curHistDriver + stepNewBinding,
		// workingRows = curRows + stepRows) using call step-1's calibration, publishing
		// any new CompactionView before FIT_REQ(step).
		workingTokens := curHistDriver + stepNewBinding
		workingRows := curRows + stepRows
		coveredThroughOrd := nextOrd + stepRows - 1
		budgetEst := pc11BackgroundBudgetTokens(calibratedActive, workingTokens, prevReportedPrompt, prevTranscriptEst, manifest.Window.EffectiveLiveBudgetTokens)
		_, rowTriggered, _, backgroundEligible := pc11DeclaredCompactionTrigger(
			budgetEst, manifest.Window.EffectiveLiveBudgetTokens, hardCeiling,
			workingRows+workflowBoundaryChromeRows, workingRows+workflowBoundaryChromeRows, maxLiveRows, compPolicy,
		)
		if step == 1 {
			backgroundEligible = false
		}
		authorizedCut := false
		retCap := 0
		retMin := 0
		restartCutoffReset := workload == "restart_mid_session" && step == 151 && cutCount > 0
		if backgroundEligible && pc11AttemptAdmitted(attemptSuppressedOrd, coveredThroughOrd) {
			// Preview the first eligible slice of unprotected turns to render the real
			// 2-row compaction replacement (checkpoint bridge + RenderContinuation).
			estSlice := make([]pc11HistTurn, 0, min(len(histTurns), compPolicy.messageSlice/2))
			for i := 0; i < min(len(histTurns), wsStart) && len(estSlice) < max(1, compPolicy.messageSlice/2); i++ {
				if !histTurns[i].isProtectedIntent {
					estSlice = append(estSlice, histTurns[i])
				}
			}
			_, repBindTok, _, _, repErr := pc11RenderScriptedCompactionReplacement(
				manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, estSlice, counter,
			)
			if repErr != nil {
				return pc11ScriptedWorkloadPlan{}, repErr
			}
			evalPolicy := compPolicy
			evalPolicy.summaryMessageTokens = repBindTok
			// Pure canonical compaction.go:80-90 + compactor.go:119-122 + attempt_control.go:136-145:
			// checks under_target (workingTokens <= maxTokens) before selecting a replacement,
			// never deducting simulator wire stepNewCap or standing framing.
			dropCount, adopt, suppress, attemptReason := pc11EvaluateBackgroundCompactionAttempt(
				workingTokens, workingRows, targetTokens, rowTriggered, histTurns, wsStart, evalPolicy,
			)
			if adopt {
				attemptSuppressedOrd = pc11SettleBackgroundAttempt(coveredThroughOrd, true, suppress, attemptReason, false)
				droppedTurns := make([]pc11HistTurn, 0, dropCount)
				updated := make([]pc11HistTurn, 0, len(histTurns)-dropCount+1)
				droppedSoFar := 0
				droppedRows := 0
				for _, turn := range histTurns {
					if !turn.isProtectedIntent && droppedSoFar < dropCount {
						droppedTurns = append(droppedTurns, turn)
						curHistDriver -= turn.driverTokens()
						curHistCap -= turn.capTokens
						curHistMin -= turn.minTokens
						curRows -= turn.rows
						droppedRows += turn.rows
						droppedSoFar++
						continue
					}
					updated = append(updated, turn)
				}
				var nextCont *messageview.Continuation
				var repFitBindTok, repWireTok int
				nextCont, repBindTok, repFitBindTok, repWireTok, repErr = pc11RenderScriptedCompactionReplacement(
					manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, droppedTurns, counter,
				)
				if repErr != nil {
					return pc11ScriptedWorkloadPlan{}, repErr
				}
				repProviderWireTok := repWireTok
				if providerCounter.Identity != counter.Identity {
					_, _, _, repProviderWireTok, repErr = pc11RenderScriptedCompactionReplacement(
						manifest.Window.EffectiveLiveBudgetTokens, priorContinuation, droppedTurns, providerCounter,
					)
					if repErr != nil {
						return pc11ScriptedWorkloadPlan{}, repErr
					}
				}
				priorContinuation = nextCont
				authorizedCut = true
				cutCount++
				if firstCutStep == 0 {
					firstCutStep = step
				}
				// Place the 2-row compaction replacement ahead of page.retained
				// (session_reduction.go:22-23,63). Keep canonical binding,
				// publisher-projected fit binding, and simulator wire tokens distinct.
				summaryTurn := pc11HistTurn{
					capTokens:        repWireTok,
					minTokens:        0,
					providerUsageCap: repProviderWireTok,
					bindingTokens:    repBindTok,
					fitBindingTokens: repFitBindTok,
					rows:             pc11CompactionReplacementRows,
					isSummary:        true,
				}
				prePublishHist := histTurns
				histTurns = append([]pc11HistTurn{summaryTurn}, updated...)
				// CompactionView covers through coveredThroughOrd post-FilterPromptHistory,
				// so initial workflow boundary chrome rows are never reloaded again, and
				// the new view generation invalidates any prior in-memory heldFit cutoff
				// and retires prior foreground omission notices.
				workflowBoundaryChromeRows = 0
				heldFitStart = 0
				viewCoveredThroughOrd = coveredThroughOrd
				// projection.go:256-289 (applyViewWithSnapshot) + stable_cutoff.go:271-283:
				// APPLY_VIEW calls holdWorkingSet on the supplied pre-view history
				// (prePublishHist), hitting cutoffViewChanged (clearing st.work to 0) and
				// computing + persisting the updated st.work in the same update, then
				// splicing with planViewSplice.
				if len(prePublishHist) > 1 {
					wsStartOrd = pc11ResolveWorkingSetStartOrd(prePublishHist, 0, nextOrd, stepRows, stepNewBinding, stepBindingBytes, wsAllocRows, wsAllocTokens)
					heldWorkOrd = wsStartOrd
				} else {
					heldWorkOrd = 0
				}
				wsStart = pc11MapWorkingSetIndex(histTurns, wsStartOrd)
				curHistDriver += repBindTok
				curHistCap += repWireTok
				curRows += pc11CompactionReplacementRows
				triggerName := "background_pct"
				if rowTriggered {
					triggerName = "background_rows"
				}
				cutSteps = append(cutSteps, PC11AuthorizedCutStep{
					CoordOccurrence: step,
					PhysicalStep:    step + 1,
					Trigger:         triggerName,
					DroppedRows:     droppedRows,
					ReplacementRows: pc11CompactionReplacementRows,
					RetainedRows:    curRows,
				})
			} else if nextSup := pc11SettleBackgroundAttempt(coveredThroughOrd, false, suppress, attemptReason, false); nextSup > 0 {
				// host_48cell_matrix_test.go:1018,1352 wires UtilityCallsDisabled,
				// so synthesis fallback publishes nothing (synthesisPublished=false)
				// and settleSynthesis records attemptNoReduction.
				attemptSuppressedOrd = nextSup
			}
		}
		if restartCutoffReset && !authorizedCut {
			// Documented restart-after-compaction cutoff rebuild (stable_cutoff.go:255):
			// losing in-memory cutoffTracker state after Boot 1 compaction costs one
			// explained reset when Boot 2 cold-start BG_PAGE did not already publish;
			// uncompacted sessions (cutCount == 0) stay warm (I8).
			authorizedCut = true
			cutCount++
			cutSteps = append(cutSteps, PC11AuthorizedCutStep{
				CoordOccurrence: step,
				PhysicalStep:    step + 1,
				Trigger:         "cutoff_rebuilt",
				RetainedRows:    curRows,
			})
		}
		if !authorizedCut && len(histTurns) > 1 && wsStartOrd > heldWorkOrd {
			// projection.go:289 + stable_cutoff.go:407-409: APPLY_VIEW's
			// holdWorkingSet persists st.work when start > st.work.ord on the same
			// view generation.
			heldWorkOrd = wsStartOrd
		}
		// Foreground request fit operates on the visible held-fit slice of canonical
		// history plus any active disjoint omission notices (request_fit.go:153-162,
		// 245,338-341,457-514), advancing heldFitStart without mutating durable histTurns.
		visTurns, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra := pc11VisibleTurns(histTurns, heldFitStart, wsStart, viewCoveredThroughOrd)
		omissionIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
		omissionBindTok, omissionWireTok, omErr := pc11MeasureOmissionNotices(omissionIntervals, counter)
		if omErr != nil {
			return pc11ScriptedWorkloadPlan{}, omErr
		}
		// Compute exact modelcall.EstimateRequestInput (request_budget.go:44-60)
		// per-message (+16) and marshaled ToolCalls overhead over
		// compaction.EstimateMessagesTokens so request_fit.go:107
		// (max(EstimateRequestInput, observed*1.1)) fires identically on both routes.
		frameMsgCount := 3 // standingPrompt + toolProcedures + coordBoard
		if src.fitPreHistoryAgentsMD > 0 {
			frameMsgCount += 2 // agentsMDIndex + preHistoryAgentsMD
		}
		if workload == "implementation_long" || workload == "worker_fanout" {
			frameMsgCount++ // activeWorkflow
		}
		if fitStepTurnState > 0 {
			frameMsgCount++ // turnState
		}
		if workload == "worker_fanout" && step >= 2 {
			frameMsgCount++ // implementSpawn
		}
		// Each frame message has ToolCalls==nil -> json.Marshal(nil)=="null" (+1 token).
		frameEstOverhead := frameMsgCount * 17
		stepOAIToolExtra := pc11ScriptedCoordinatorTurnOAIToolExtra(workload, step, wSpec.coordCalls, src.occ)
		stepReqEstTCDelta := pc11ScriptedCoordinatorTurnReqEstTCDelta(workload, winSpec.ID, step, wSpec.coordCalls, stepModIdx)
		visMsgCount := visRows + len(omissionIntervals) + stepRows
		visToolCallMsgs := 0
		visReqEstTCDelta := 0
		for _, vt := range visTurns {
			if vt.reqEstTCDelta > 0 {
				visToolCallMsgs++
				visReqEstTCDelta += vt.reqEstTCDelta
			}
		}
		if stepReqEstTCDelta > 0 {
			visToolCallMsgs++
			visReqEstTCDelta += stepReqEstTCDelta
		}
		histEstOverhead := visMsgCount*16 + (visMsgCount - visToolCallMsgs) + visReqEstTCDelta
		fgFit, fgBudget, fgReserve := pc11ForegroundFitTriggerCalibratedWithWindow(
			calibratedActive, fitFrameInput, visFitDriver+omissionBindTok, stepNewFitBinding, hardCeiling, physicalResidual,
			manifest.Window.PhysicalWindowTokens, manifest.Window.ExpectedHeadroom, manifest.Window.ExpectedOutputReserve,
			prevReportedPrompt, prevTranscriptEst, src.coordFitToolsOnly,
			frameEstOverhead, histEstOverhead, visProjectedFitDriver-visFitDriver,
		)
		if fgFit {
			targetRows := maxLiveRows - stepRows
			beforeRows := visRows
			var droppedCount, nextHeld int
			var fitErr error
			// DeterministicFitWithReserve (deterministic_fit.go:35-38) runs after
			// the current step's incoming exchange (stepRows) is already appended
			// to projection.history, so those stepRows occupy part of the
			// keepRecentMessages (16) recent-tail floor. Because visTurns here is
			// pre-append, reserve keepRecentMessages - stepRows prior body rows so
			// total retained body rows (prior + stepRows) equals keepRecentMessages.
			preAppendMinTailRows := max(0, compPolicy.keepRecentMessages-stepRows)
			visTurns, _, visCap, visMin, visRows, droppedCount, nextHeld, omissionBindTok, omissionWireTok, fitErr = pc11ForegroundFitWithOmissionRefit(
				histTurns, heldFitStart, workflowBoundaryChromeRows,
				visTurns, visFitDriver, visCap, visMin, visRows,
				fgBudget, fgReserve, trimNoticeTokens, omissionBindTok, omissionWireTok, targetRows, preAppendMinTailRows,
				counter,
			)
			if fitErr != nil {
				return pc11ScriptedWorkloadPlan{}, fitErr
			}
			// Require actual drop progress (never dropping protected intent or summary head).
			if droppedCount > 0 {
				heldFitStart = nextHeld
				// noteFit (stable_cutoff.go:434-436): the active working-set cutoff
				// follows a tighter foreground fit so background compaction can
				// summarize exchanges already omitted by the fit.
				heldWorkOrd = pc11NoteFitWorkingSetOrd(histTurns, heldFitStart, heldWorkOrd)
				if heldWorkOrd > wsStartOrd {
					wsStartOrd = heldWorkOrd
				}
				if heldFitStart > wsStart {
					wsStart = heldFitStart
				}
				visProviderCap = 0
				visOAIToolExtra = 0
				for _, vt := range visTurns {
					if vt.providerUsageCap > 0 {
						visProviderCap += vt.providerUsageCap
					} else {
						visProviderCap += vt.capTokens
					}
					visOAIToolExtra += vt.oaiToolExtra
				}
				// Recompute visFitDriver against updated heldFitStart/wsStart so
				// request_fit.go:103 and turn_request.go:184 share one transcript estimate.
				_, visFitDriver, _, _, _, _, _, _ = pc11VisibleTurns(histTurns, heldFitStart, wsStart, viewCoveredThroughOrd)
				if !authorizedCut {
					authorizedCut = true
					cutCount++
					if firstCutStep == 0 {
						firstCutStep = step
					}
					cutSteps = append(cutSteps, PC11AuthorizedCutStep{
						CoordOccurrence: step,
						PhysicalStep:    step + 1,
						Trigger:         "foreground_fit",
						DroppedRows:     beforeRows - visRows,
						RetainedRows:    visRows,
					})
				} else if len(cutSteps) > 0 {
					// Preserve both causes in diagnostics while charging one physical cut.
					cutSteps[len(cutSteps)-1].Trigger += "+foreground_fit"
					cutSteps[len(cutSteps)-1].RetainedRows = visRows
				}
			}
		}
		expectedLeadingNotice := ""
		if authorizedCut {
			retCap = visCap + omissionWireTok
			if routeKind == "automatic_prefix" {
				// Account for OpenAI tool_call JSON framing once on retained
				// turns after a cut (wire_openai.go:183-190).
				retCap += visOAIToolExtra
				// When foreground fit omits leading pre-opener chrome rows [1..chrome]
				// on automatic_prefix, omission_notice.go:252 inserts a role="system"
				// coverage notice right after AGENTS.md; carry its exact host-rendered
				// text so extractPC11TierHits isolates ONLY that exact block from
				// standing (leaving wireStandingEnd untouched for history coverage).
				postIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
				if workflowBoundaryChromeRows > 0 && len(postIntervals) > 0 &&
					postIntervals[0][0] == 1 && postIntervals[0][1] == int64(workflowBoundaryChromeRows) {
					nText, nErr := pc11RenderOmissionNotice(1, int64(workflowBoundaryChromeRows))
					if nErr != nil {
						return pc11ScriptedWorkloadPlan{}, nErr
					}
					expectedLeadingNotice = nText
				}
			}
			retMin = visMin
		}
		// Accrue ONLY actual scripted history turns & rows (never volatile tail or framing overhead).
		// On restart_mid_session step 151, store Boot 1's checkpoint assistant reply (unprotected,
		// 1 row, 0 tool calls) separately from Boot 2's new human user prompt (isProtectedIntent=true, 1 row).
		if workload == "restart_mid_session" && step == 151 {
			ckptCap := src.occ.restartCkptTok
			boot2Cap := src.occ.restartBoot2PromptTok
			ckptProv := providerSrc.occ.restartCkptTok
			boot2Prov := providerSrc.occ.restartBoot2PromptTok
			ckptBind := src.hostEstOcc.restartCkptTok
			boot2Bind := src.hostEstOcc.restartBoot2PromptTok
			ckptTurn := pc11HistTurn{capTokens: ckptCap, minTokens: ckptCap, providerUsageCap: ckptProv, bindingTokens: ckptBind, bindingBytes: max(1, src.occ.restartCkptBytes), fitBindingTokens: ckptBind, oaiToolExtra: 0, startOrd: nextOrd, rows: 1, isProtectedIntent: false}
			boot2Turn := pc11HistTurn{capTokens: boot2Cap, minTokens: boot2Cap, providerUsageCap: boot2Prov, bindingTokens: boot2Bind, bindingBytes: max(1, src.occ.restartBoot2PromptBytes), fitBindingTokens: boot2Bind, oaiToolExtra: 0, startOrd: nextOrd + 1, rows: 1, isProtectedIntent: true}
			histTurns = append(histTurns, ckptTurn, boot2Turn)
		} else {
			newTurn := pc11HistTurn{
				capTokens:         stepNewCap,
				minTokens:         stepNewMin,
				providerUsageCap:  stepNewProviderCap,
				bindingTokens:     stepNewBinding,
				bindingBytes:      stepBindingBytes,
				fitBindingTokens:  stepNewFitBinding,
				oaiToolExtra:      stepOAIToolExtra,
				reqEstTCDelta:     stepReqEstTCDelta,
				startOrd:          nextOrd,
				modIdx:            stepModIdx,
				readIdx:           stepReadIdx,
				rows:              stepRows,
				isProtectedIntent: step == 1,
			}
			histTurns = append(histTurns, newTurn)
		}
		nextOrd += stepRows
		curHistDriver += stepNewBinding
		curHistCap += stepNewCap
		curHistMin += stepNewMin
		curRows += stepRows
		// Update in-memory token calibration from the actually sent (visible) request
		// for the next call (turn_request.go:184, stream.go:424):
		//   - prevTranscriptEst: host tokenest.EstimateDefault excluding req.Tools.
		//   - prevReportedPrompt: provider-tokenizer billed input (independent of billing counter).
		oaiToolExtra := 0
		if routeKind == "automatic_prefix" {
			oaiToolExtra = visOAIToolExtra + stepOAIToolExtra + providerSrc.openaiToolsWrapperDelta
		}
		providerOmissionWireTok := omissionWireTok
		if providerCounter.Identity != counter.Identity {
			postOmIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
			_, providerOmissionWireTok, omErr = pc11MeasureOmissionNotices(postOmIntervals, providerCounter)
			if omErr != nil {
				return pc11ScriptedWorkloadPlan{}, omErr
			}
		}
		prevTranscriptEst = src.fitStandingPromptOnly + src.fitPreHistoryAgentsMD + fitStepVolatile + visFitDriver + omissionBindTok + stepNewFitBinding
		prevReportedPrompt = providerStandingDriver + providerStepVolatile + visProviderCap + providerOmissionWireTok + stepNewProviderCap + oaiToolExtra

		stepNewCapBilled := stepNewCap
		if routeKind == "automatic_prefix" {
			stepNewCapBilled += stepOAIToolExtra
		}
		steps = append(steps, pc11ScriptedStepSpec{
			producer:                      modelcall.ProducerCoordinator,
			occurrenceIndex:               step,
			streamKey:                     "coordinator",
			checkpoint:                    pc11CheckpointLabel(workload, string(modelcall.ProducerCoordinator), step, 0),
			standingWriteCapTokens:        coordStandingCap,
			minStableStandingTokens:       stepStandingMin,
			newHistoryCapTokens:           stepNewCapBilled,
			newHistoryBindingTokens:       stepNewBinding,
			newHistoryFitBindingTokens:    stepNewFitBinding,
			minStableHistoryPerTurn:       stepNewMin,
			volatileTailTokens:            stepVolatile,
			framingAllowanceTokens:        framingAllowance,
			authorizedStandingTransition:  authorizedStanding,
			authorizedCut:                 authorizedCut,
			retainedCapAfterCut:           retCap,
			retainedMinAfterCut:           retMin,
			expectedLeadingOmissionNotice: expectedLeadingNotice,
			stepGap:                       2 * time.Second,
		})
	}

	if wSpec.workerCalls > 0 {
		workerStep := 0
		for wOrd := 1; wOrd <= 3; wOrd++ {
			for turn := 1; turn <= 2; turn++ {
				workerStep++
				wTok := src.occ.workerPromptTurn
				if turn == 2 {
					wTok = src.occ.workerReadTurn
				}
				steps = append(steps, pc11ScriptedStepSpec{
					producer:                modelcall.ProducerWorker,
					occurrenceIndex:         turn,
					workerOrdinal:           wOrd,
					streamKey:               fmt.Sprintf("worker:%d", wOrd),
					checkpoint:              pc11CheckpointLabel(workload, string(modelcall.ProducerWorker), wSpec.coordCalls, workerStep),
					standingWriteCapTokens:  workerStandingCap,
					minStableStandingTokens: workerStandingMin,
					newHistoryCapTokens:     wTok,
					minStableHistoryPerTurn: wTok,
					volatileTailTokens:      src.workerVolatileTail,
					framingAllowanceTokens:  192,
					stepGap:                 2 * time.Second,
				})
			}
		}
	}

	return pc11ScriptedWorkloadPlan{
		inputs:                 inputs,
		authorizedCutCount:     cutCount,
		firstAuthorizedCutStep: firstCutStep,
		authorizedCutSteps:     cutSteps,
		steps:                  steps,
	}, nil
}

type pc11AlignedStep struct {
	planStep  pc11ScriptedStepSpec
	logicalID string
	route     string
	model     string
	stepIndex int
}

// alignPC11PlanToCapturedExchanges maps each independent plan step to its
// corresponding captured exchange by (producer, occurrence_index[, workerOrdinal])
// WITHOUT allowing captured wire contents to alter any plan token count, cut,
// standing transition, or ceiling.
func alignPC11PlanToCapturedExchanges(
	plan pc11ScriptedWorkloadPlan,
	exchanges []PairedCapturedExchange,
	defaultModel string,
) []pc11AlignedStep {
	type planKey struct {
		producer modelcall.SessionProducerKind
		worker   int
		occ      int
	}
	byKey := make(map[planKey]pc11ScriptedStepSpec, len(plan.steps))
	for _, s := range plan.steps {
		byKey[planKey{producer: s.producer, worker: s.workerOrdinal, occ: s.occurrenceIndex}] = s
	}

	used := make(map[planKey]bool, len(plan.steps))
	aligned := make([]pc11AlignedStep, 0, len(plan.steps))
	coordOcc := 0
	utilityOcc := 0
	workerSessOrd := make(map[string]int)
	workerTurnOcc := make(map[int]int)

	for i, ex := range exchanges {
		stepNum := i + 1
		prod := modelcall.SessionProducerKind(ex.Producer)
		var k planKey
		switch prod {
		case modelcall.ProducerCoordinator:
			coordOcc++
			k = planKey{producer: prod, occ: coordOcc}
		case modelcall.ProducerWorker:
			ord, ok := workerSessOrd[ex.SessionID]
			if !ok {
				ord = len(workerSessOrd) + 1
				workerSessOrd[ex.SessionID] = ord
			}
			workerTurnOcc[ord]++
			k = planKey{producer: prod, worker: ord, occ: workerTurnOcc[ord]}
		default:
			utilityOcc++
			k = planKey{producer: modelcall.ProducerSessionTitle, occ: utilityOcc}
		}
		ps, ok := byKey[k]
		if !ok || used[k] {
			continue
		}
		used[k] = true
		model := strings.TrimSpace(ex.Model)
		if model == "" {
			model = defaultModel
		}
		aligned = append(aligned, pc11AlignedStep{
			planStep:  ps,
			logicalID: ex.LogicalID,
			route:     ex.Route,
			model:     model,
			stepIndex: stepNum,
		})
	}

	nextStep := len(exchanges)
	for _, s := range plan.steps {
		k := planKey{producer: s.producer, worker: s.workerOrdinal, occ: s.occurrenceIndex}
		if used[k] {
			continue
		}
		nextStep++
		aligned = append(aligned, pc11AlignedStep{
			planStep:  s,
			logicalID: fmt.Sprintf("expected-%s-%d-%d", s.producer, s.workerOrdinal, s.occurrenceIndex),
			route:     plan.inputs.Route,
			model:     defaultModel,
			stepIndex: nextStep,
		})
	}
	return aligned
}

// buildPC11ReferenceStepsFromPlan simulates independent scripted publication,
// residency, and TTL expiry strictly from the aligned plan steps without
// reading ANY candidate wire body or observed prefix length.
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

// validatePC11WorkloadOrdering enforces causal producer ordering for
// worker_fanout:
//   - coord 2 dispatch occurs strictly before every worker exchange,
//   - coord 3 parks on wait(all_workers_idle) before coord 4 wakes,
//   - every worker exchange completes strictly before coord 4 (legitimate wake),
//   - exactly 3 distinct worker sessions each complete 2 strictly ordered turns,
//   - 5 coordinator, 6 worker, and >=1 utility exchanges are present.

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

