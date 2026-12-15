package promptcache

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"gopkg.in/yaml.v3"
)

type pc11DeclaredCompactionPolicy struct {
	budgetTriggerPct         int
	targetTokensPct          int
	hardCeilingPct           int
	pruneProtectTailMessages int
	keepRecentMessages       int
	messageSlice             int
	summaryMessageTokens     int
	sessionMinSavingsTokens  int
	minSavingsPct            int
}

// pc11LoadDeclaredCompactionPolicy reads declared compaction bounds directly
// from shipped compaction.yaml without calling production compaction decision
// helpers (architecture.md: independent workload oracle).
func pc11LoadDeclaredCompactionPolicy(cfg ConfigBudgetSnapshot) (pc11DeclaredCompactionPolicy, error) {
	raw, err := config.Read(config.Rel("packs/painted-wolf/platform/host/compaction.yaml"))
	if err != nil {
		return pc11DeclaredCompactionPolicy{}, fmt.Errorf("read compaction.yaml: %w", err)
	}
	var doc struct {
		BudgetTriggerPct         int `yaml:"budget_trigger_pct"`
		TargetTokensPct          int `yaml:"target_tokens_pct"`
		HardCeilingPct           int `yaml:"hard_ceiling_pct"`
		PruneProtectTailMessages int `yaml:"prune_protect_tail_messages"`
		KeepRecentMessages       int `yaml:"keep_recent_messages"`
		MessageSlice             int `yaml:"message_slice"`
		SummaryMessageTokens     int `yaml:"summary_message_tokens"`
		SessionMinSavingsTokens  int `yaml:"session_min_savings_tokens"`
		MinSavingsPct            int `yaml:"min_savings_pct"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return pc11DeclaredCompactionPolicy{}, fmt.Errorf("parse compaction.yaml: %w", err)
	}
	p := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         doc.BudgetTriggerPct,
		targetTokensPct:          doc.TargetTokensPct,
		hardCeilingPct:           doc.HardCeilingPct,
		pruneProtectTailMessages: doc.PruneProtectTailMessages,
		keepRecentMessages:       doc.KeepRecentMessages,
		messageSlice:             doc.MessageSlice,
		summaryMessageTokens:     doc.SummaryMessageTokens,
		sessionMinSavingsTokens:  doc.SessionMinSavingsTokens,
		minSavingsPct:            doc.MinSavingsPct,
	}
	if cfg.BudgetTriggerPct > 0 {
		p.budgetTriggerPct = cfg.BudgetTriggerPct
	}
	if p.budgetTriggerPct <= 0 {
		p.budgetTriggerPct = 60
	}
	if p.targetTokensPct <= 0 {
		p.targetTokensPct = 35
	}
	if p.hardCeilingPct <= 0 {
		// live_budget.go:161 resets HardCeilingTokens and NormalizeConfig
		// derives it from ModelContextWindow * 85 / 100 (compactor_config.go:278).
		p.hardCeilingPct = 85
	}
	if p.pruneProtectTailMessages <= 0 {
		p.pruneProtectTailMessages = 8
	}
	if p.keepRecentMessages < p.pruneProtectTailMessages {
		p.keepRecentMessages = max(16, p.pruneProtectTailMessages)
	}
	if p.messageSlice <= 0 {
		p.messageSlice = 80
	}
	if p.summaryMessageTokens <= 0 {
		p.summaryMessageTokens = 512
	}
	if p.sessionMinSavingsTokens <= 0 {
		p.sessionMinSavingsTokens = 256
	}
	if p.minSavingsPct < 25 {
		// Estimated token measurements require at least 25% savings
		// (compaction_measure.go:108-110).
		p.minSavingsPct = 25
	}
	return p, nil
}

// pc11DeclaredCompactionTrigger evaluates the declared compaction policy
// independently from fixture inputs (percentage threshold, hard ceiling, and
// row bound). It distinguishes immediate foreground hard-ceiling overflow from
// background compaction scheduling eligibility.
func pc11DeclaredCompactionTrigger(
	budgetEst, effectiveLiveBudget, hardCeiling, curRows, nextRows, maxLiveRows int,
	policy pc11DeclaredCompactionPolicy,
) (foregroundFit, rowTriggered, pctTriggered, backgroundEligible bool) {
	foregroundFit = hardCeiling > 0 && budgetEst > hardCeiling
	rowTriggered = maxLiveRows > 0 && nextRows > maxLiveRows
	pctTriggered = effectiveLiveBudget > 0 && policy.budgetTriggerPct > 0 &&
		budgetEst*100 >= effectiveLiveBudget*policy.budgetTriggerPct
	backgroundEligible = curRows > policy.pruneProtectTailMessages && (rowTriggered || pctTriggered)
	return foregroundFit, rowTriggered, pctTriggered, backgroundEligible
}

type pc11HistTurn struct {
	capTokens         int
	minTokens         int
	providerUsageCap  int // provider-tokenizer wire usage for calibration (independent of billing counter)
	bindingTokens     int // unprojected canonical EstimateMessagesTokens (compaction.go:76)
	bindingBytes      int // canonical_window.go:353-369 estimateSingleMessageBytes (0 falls back to driverTokens()*4)
	fitBindingTokens  int // publisher-projected EstimateMessagesTokens (request_fit.go:103)
	oaiToolExtra      int // OpenAI tool_call JSON framing delta for this turn (0 if no tool calls)
	reqEstTCDelta     int // modelcall.EstimateRequestInput marshaled []api.ToolCall delta (0 if no tool calls)
	startOrd          int // canonical transcript start ordinal (0 for synthetic summary rows)
	modIdx            int // 1-based scripted module file index (0 for non-read turns; differs from readIdx on restart Boot 2)
	readIdx           int // 1-based scripted read/command handle index (0 for non-read turns)
	rows              int
	isSummary         bool
	isProtectedIntent bool
}

func (t pc11HistTurn) driverTokens() int {
	if t.bindingTokens > 0 {
		return t.bindingTokens
	}
	return t.capTokens
}

func (t pc11HistTurn) driverBytes() int {
	if t.bindingBytes > 0 {
		return t.bindingBytes
	}
	return t.driverTokens() * 4
}

func (t pc11HistTurn) fitDriverTokens() int {
	if t.fitBindingTokens > 0 {
		return t.fitBindingTokens
	}
	return t.driverTokens()
}

// pc11VisibleTurns projects canonical transcript turns through the in-memory
// foreground held-fit cutoff (request_fit.go:245 applyFitCut), always retaining
// compaction summaries and protected user-intent rows. When viewCoveredThroughOrd
// > 0, planViewSplice (working_set.go:233-252) caps the view.Messages splice at
// min(viewCoveredThroughOrd, wsStartOrd-1): retained non-summary turns before
// wsStart whose end ordinal <= viewCoveredThroughOrd come from view.Messages
// (projection.go:155-164,293-300: tool rows do not rehydrate ToolFeedback), so
// BOTH request_fit.go:103 and turn_request.go:184 count unprojected driverTokens()
// on the same candidate.Messages / req.Messages; turns at/after wsStart OR
// appended after viewCoveredThroughOrd come from canonical tail and contribute
// publisher-projected fitDriverTokens().
func pc11VisibleTurns(canonical []pc11HistTurn, heldFitStart, wsStart, viewCoveredThroughOrd int) (vis []pc11HistTurn, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra int) {
	if heldFitStart < 0 {
		heldFitStart = 0
	}
	if heldFitStart > len(canonical) {
		heldFitStart = len(canonical)
	}
	vis = make([]pc11HistTurn, 0, len(canonical))
	for i, t := range canonical {
		if i < heldFitStart && !t.isSummary && !t.isProtectedIntent {
			continue
		}
		inSplicedView := viewCoveredThroughOrd > 0 &&
			i < wsStart &&
			!t.isSummary &&
			!t.isProtectedIntent &&
			t.startOrd > 0 &&
			t.startOrd+t.rows-1 <= viewCoveredThroughOrd
		visTurn := t
		if inSplicedView {
			// Preserve the spliced view.Messages cost on the visible copy (without
			// mutating canonical histTurns) so foreground drop loops and request_fit.go:103
			// / turn_request.go:184 use the unprojected spliced estimate.
			visTurn.fitBindingTokens = t.driverTokens()
		}
		vis = append(vis, visTurn)
		visFitDriver += visTurn.fitDriverTokens()
		// model_metadata.go:200 (Registry.RequestBudget) runs transcript.Project(req.Messages)
		// before modelcall.EstimateRequestInput, so raw EstimateRequestInput sees projected
		// tool results even for retained view.Messages turns.
		visProjectedFitDriver += t.fitDriverTokens()
		visCap += t.capTokens
		visMin += t.minTokens
		if t.providerUsageCap > 0 {
			visProviderCap += t.providerUsageCap
		} else {
			visProviderCap += t.capTokens
		}
		visRows += t.rows
		visOAIToolExtra += t.oaiToolExtra
	}
	return vis, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra
}

func pc11AdvanceHeldFitStart(canonical []pc11HistTurn, heldFitStart, droppedCount int) int {
	pos := heldFitStart
	dropped := 0
	for pos < len(canonical) && dropped < droppedCount {
		if !canonical[pos].isSummary && !canonical[pos].isProtectedIntent {
			dropped++
		}
		pos++
	}
	return pos
}

// pc11BackgroundBudgetTokens independently models the declared background
// compaction budget scaling (compaction.go:76, compaction_token_observation.go:43-49)
// using pure fixture integer arithmetic (never calling production ProjectBilled):
//   - Before observation (cold start or immediately after reboot): adds the
//     clamped cold-start reserve min(15000, effectiveLiveBudget*25/100) to
//     history-only canonical workingEst.
//   - After observation: scales workingEst by the floored integer ratio
//     workingEst * prevReportedPrompt / prevTranscriptEst when
//     prevReportedPrompt > prevTranscriptEst (flooring at workingEst otherwise).
//
// Here prevReportedPrompt is the scripted prior call's billed wire input
// (standing + tools + volatile + wire-projected history), while
// prevTranscriptEst is the canonical message estimate excluding tools
// (turn_request.go:184). By contrast, foreground request fit (request_fit.go:101-108)
// adds tools into TranscriptEstimate before scaling and then applies a +10%
// composition-change margin onto the full frame+history input.
func pc11BackgroundBudgetTokens(calibratedActive bool, workingEst, prevReportedPrompt, prevTranscriptEst, effectiveLiveBudget int) int {
	if workingEst < 0 {
		workingEst = 0
	}
	cold := 15000
	if effectiveLiveBudget > 0 {
		if capCold := effectiveLiveBudget * 25 / 100; cold > capCold {
			cold = capCold
		}
	}
	if !calibratedActive || prevReportedPrompt <= 0 || prevTranscriptEst <= 0 {
		return workingEst + cold
	}
	if prevReportedPrompt <= prevTranscriptEst {
		return workingEst
	}
	return int(int64(workingEst) * int64(prevReportedPrompt) / int64(prevTranscriptEst))
}

// pc11MeetsCompactionSavingsFloor checks both the absolute minimum savings
// (session_min_savings_tokens) and the percentage savings floor (>= 25% for
// estimated token counts, matching compaction_measure.go:108-113).
func pc11MeetsCompactionSavingsFloor(droppedNewTokens int, policy pc11DeclaredCompactionPolicy) bool {
	if droppedNewTokens <= policy.summaryMessageTokens {
		return false
	}
	pct := max(policy.minSavingsPct, 25)
	minSavings := max(policy.sessionMinSavingsTokens, (droppedNewTokens*pct+99)/100)
	return droppedNewTokens-policy.summaryMessageTokens >= minSavings
}

// pc11EvaluateBackgroundAdoption distinguishes background scheduling from a
// justified compaction adoption:
//   - Never drops protected/recent rows below max(pruneProtectTailMessages, keepRecentMessages).
//   - Starts with declared message_slice as the initial page limit and requires
//     both absolute and >=25% savings (pc11MeetsCompactionSavingsFloor) even on
//     rowTriggered pages, doubling the page up to min(MaxCompactionRows, initial*4)
//     when the first page fails the usefulness test (matching reduction_page.go).
//   - Hard row recovery (simRows+1 < curRows without meeting token savings) is
//     permitted ONLY after the page has grown to exhaust all eligible rows up to
//     maxPageRows — never bypassing savings checks on the initial page.
func pc11EvaluateBackgroundAdoption(
	histTurns []pc11HistTurn,
	curHistDriver, curRows, targetRoom int,
	rowTriggered bool,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt bool) {
	return pc11EvaluateBackgroundAdoptionBounded(histTurns, len(histTurns), curHistDriver, curRows, targetRoom, rowTriggered, policy)
}

// pc11AttemptResumeRows matches attempt_ledger.go:17: after a no-reduction
// background compaction attempt, repeat attempts for the same generation/rule
// are suppressed until 32 new canonical rows are appended or a new user intent
// arrives (attempt_control.go:70-94, 129-145).
const pc11AttemptResumeRows = 32

func pc11AttemptAdmitted(suppressedAtOrd, currentOrd int) bool {
	if suppressedAtOrd <= 0 {
		return true
	}
	return currentOrd-suppressedAtOrd >= pc11AttemptResumeRows
}

// pc11CompactionReplacementRows is the canonical row count emitted by
// compactionReplacement (compactor.go:142-175): 1 user checkpoint bridge +
// 1 assistant continuation summary.
const pc11CompactionReplacementRows = 2

// pc11MinimalCompactionReplacementTokens returns the canonical
// EstimateMessagesTokens of compactionReplacement(source, nil, compactionSummary{}, "")
// used by session_reduction.go:34-37 to test whether any reduction is reclaimable
// before rendering a full continuation summary.
func pc11MinimalCompactionReplacementTokens() int {
	const checkpointBridge = "Prior conversation compacted. Continuation context follows."
	return compaction.EstimateMessagesTokens([]compaction.ContextMessage{
		{Role: string(api.MessageRoleUser), Content: checkpointBridge},
		{Role: string(api.MessageRoleAssistant), Content: ""},
	})
}

// pc11EvaluateBackgroundCompactionAttempt models compaction.go:80-90,
// compactor.go:119-122, session_reduction.go:34-37,64-80, and
// attempt_control.go:136-145 in pure canonical units:
//   - maxTokens = cfg.TargetTokens (lowered to workingTokens-1 only under rowPressure).
//   - If canonical workingTokens <= maxTokens, baseline.Compact returns reason="under_target"
//     and attempts.settlePage suppresses repeat attempts for attemptResumeRows (32) rows.
//   - If no eligible unprotected turns exist before wsStart, returns "protected_history"
//     (suppresses retries).
//   - If even the minimal replacement fails usefulCompaction (session_reduction.go:34-37),
//     returns "insufficient_reclaimable_space" (suppresses retries).
//   - Only if the minimal replacement clears usefulCompaction while the full rendered
//     replacement fails usefulReduction (session_reduction.go:64-80) does it return
//     "insufficient_savings" (does NOT suppress retries).
func pc11EvaluateBackgroundCompactionAttempt(
	workingTokens, workingRows, targetTokens int,
	rowTriggered bool,
	histTurns []pc11HistTurn,
	wsStart int,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt, suppress bool, reason string) {
	maxTokens := targetTokens
	if rowTriggered && workingTokens <= maxTokens {
		maxTokens = max(1, workingTokens-1)
	}
	if workingTokens <= maxTokens {
		return 0, false, true, "under_target"
	}
	hasEligible := false
	for i := 0; i < min(len(histTurns), wsStart); i++ {
		if !histTurns[i].isProtectedIntent {
			hasEligible = true
			break
		}
	}
	if !hasEligible {
		return 0, false, true, "protected_history"
	}
	dropCount, adopt = pc11EvaluateBackgroundAdoptionBounded(histTurns, wsStart, workingTokens, workingRows, maxTokens, rowTriggered, policy)
	if adopt {
		return dropCount, true, false, "adopted"
	}
	minPolicy := policy
	minPolicy.summaryMessageTokens = pc11MinimalCompactionReplacementTokens()
	if _, minUseful := pc11EvaluateBackgroundAdoptionBounded(histTurns, wsStart, workingTokens, workingRows, maxTokens, rowTriggered, minPolicy); !minUseful {
		return 0, false, true, "insufficient_reclaimable_space"
	}
	return 0, false, false, "insufficient_savings"
}

// pc11SettleBackgroundAttempt mirrors attempt_control.go:129-161 (settlePage +
// settleSynthesis):
//   - successful adoption (deterministic or synthesisPublished==true) clears
//     suppression (0);
//   - settlePage no-reduction outcomes (under_target, protected_history,
//     insufficient_reclaimable_space) settle attemptNoReduction immediately;
//   - insufficient_savings hands off to synthesis fallback; if synthesis
//     publishes (synthesisPublished==true) no suppression is recorded, whereas
//     if synthesis also publishes nothing (e.g. host_48cell_matrix_test.go:1018,1352
//     sets UtilityCallsDisabled) settleSynthesis settles attemptNoReduction and
//     suppresses repeat attempts for attemptResumeRows (32) appended rows.
func pc11SettleBackgroundAttempt(coveredThroughOrd int, adopt, suppress bool, attemptReason string, synthesisPublished bool) int {
	if adopt || synthesisPublished {
		return 0
	}
	if suppress || attemptReason == "insufficient_savings" {
		return coveredThroughOrd
	}
	return 0
}

func pc11EvaluateBackgroundAdoptionBounded(
	histTurns []pc11HistTurn,
	eligibleCount, curHistDriver, curRows, targetRoom int,
	rowTriggered bool,
	policy pc11DeclaredCompactionPolicy,
) (dropCount int, adopt bool) {
	minRetainedRows := max(policy.pruneProtectTailMessages, policy.keepRecentMessages)
	initialSlice := policy.messageSlice
	if initialSlice <= 0 {
		initialSlice = 80
	}
	maxPageRows := min(messageview.MaxCompactionRows, initialSlice*4)
	eligibleEnd := min(len(histTurns), max(0, eligibleCount))
	eligibleTurns := histTurns[:eligibleEnd]

	for pageLimit := initialSlice; ; {
		drops, simRows, droppedNewTokens, droppedNewRows, exhausted := pc11SliceBackgroundPage(
			eligibleTurns, curHistDriver, curRows, targetRoom, minRetainedRows, pageLimit, policy.keepRecentMessages,
		)
		if drops == 0 || droppedNewRows == 0 {
			return 0, false
		}
		useful := pc11MeetsCompactionSavingsFloor(droppedNewTokens, policy)
		if useful && (!rowTriggered || simRows+pc11CompactionReplacementRows < curRows) {
			return drops, true
		}
		if exhausted || pageLimit >= maxPageRows {
			// compactSession (session_reduction.go:34-37,64-80) requires usefulCompaction
			// and usefulReduction even on the final exhausted page; there is no
			// row-relief-only bypass for summary adoption.
			return 0, false
		}
		pageLimit = min(maxPageRows, max(pageLimit+1, pageLimit*2))
	}
}

// pc11ActiveWorkingSetAlloc derives the active-turn working-set allocation from
// declared constants (working_set.go:13,15,24-34 and compaction/tokens.go:92-104).
func pc11ActiveWorkingSetAlloc(effectiveLiveBudget, hardCeiling, targetTokens int) (rows, tokens int) {
	const (
		activeTurnWorkingSetRows = 128
		activeTurnRecentTokens   = 16384
		defaultColdStartTokens   = 15000
		coldStartMaxWindowPct    = 25
	)
	coldStart := defaultColdStartTokens
	if effectiveLiveBudget > 0 {
		coldStart = min(coldStart, effectiveLiveBudget*coldStartMaxWindowPct/100)
	}
	tokens = max(activeTurnRecentTokens, targetTokens/2)
	if historyShare := hardCeiling - coldStart; historyShare > 0 {
		tokens = min(tokens, historyShare)
	}
	return activeTurnWorkingSetRows, tokens
}

// pc11AdvanceWorkingSetStart holds the active working-set cutoff while its
// suffix fits within (allocRows, allocTokens) and advances it by lessReserve()
// (stable_cutoff.go:17,39-48) once exceeded.
func pc11AdvanceWorkingSetStart(histTurns []pc11HistTurn, wsStart, allocRows, allocTokens int) int {
	return pc11AdvanceWorkingSetStartWithPending(histTurns, wsStart, 0, 0, 0, allocRows, allocTokens)
}

// pc11AdvanceWorkingSetStartWithPending mirrors working_set.go:24-34,211-216 +
// canonical_window.go:353-369 + stable_cutoff.go:39-48,88-185 on the post-persist
// durable history strictly after the latest protected user-intent row
// (existing histTurns plus the current step's newly persisted rows), gating grid
// snaps on gridWindowCapable (feasible full stride + protected tail),
// forwardGridAnchorEligible (rows/tokens/bytes >= 1/3 of pick), and
// denseGridAnchorEligible (dense canonical ordinals + half reserve headroom in
// rows, tokens, and bytes).
func pc11AdvanceWorkingSetStartWithPending(histTurns []pc11HistTurn, wsStart, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens int) int {
	if len(histTurns) <= 1 {
		return 0
	}
	// working_set.go:212-216: selectWorkingSetBoundary operates strictly on
	// rows[idx+1:] after the latest protected user-intent row.
	minStart := 1
	for i := len(histTurns) - 1; i >= 0; i-- {
		if histTurns[i].isProtectedIntent {
			minStart = i + 1
			break
		}
	}
	if minStart >= len(histTurns) {
		return len(histTurns)
	}
	wsStart = min(max(wsStart, minStart), len(histTurns)-1)
	allocBytes := min(4<<20, allocTokens*4)
	if pendingBytes <= 0 && pendingTokens > 0 {
		pendingBytes = pendingTokens * 4
	}
	wsRows, wsTokens, wsBytes := pendingRows, pendingTokens, pendingBytes
	for i := wsStart; i < len(histTurns); i++ {
		wsRows += histTurns[i].rows
		wsTokens += histTurns[i].driverTokens()
		wsBytes += histTurns[i].driverBytes()
	}
	if wsRows <= allocRows && wsTokens <= allocTokens && wsBytes <= allocBytes {
		return wsStart
	}
	// Protected latest exchange bound (stable_cutoff.go:90,99): when a separate
	// pending exchange is present (pendingRows > 0), that pending exchange is the
	// protected tail, so every existing histTurns entry may be dropped (floor/pick
	// can advance to len(histTurns), leaving only the pending exchange). Without a
	// separate pending exchange, the last histTurns entry is protected (max index
	// len(histTurns)-1).
	protectedIdx := len(histTurns) - 1
	if pendingRows > 0 {
		protectedIdx = len(histTurns)
	}
	// Floor: earliest suffix fitting within alloc (stable_cutoff.go:58-70).
	floor := wsStart
	floorRows, floorTokens, floorBytes := wsRows, wsTokens, wsBytes
	for floor < protectedIdx && (floorRows > allocRows || floorTokens > allocTokens || floorBytes > allocBytes) {
		floorRows -= histTurns[floor].rows
		floorTokens -= histTurns[floor].driverTokens()
		floorBytes -= histTurns[floor].driverBytes()
		floor++
	}
	// Reserve allocation (stable_cutoff.go:39-48).
	const prefixGridRowStep = 32
	reserveRows := allocRows - min(prefixGridRowStep, allocRows/2)
	tokenReserve := min(max(2048, allocTokens/16), allocTokens/4)
	reserveTokens := allocTokens - tokenReserve
	byteReserve := min(max(8192, allocBytes/16), allocBytes/4)
	reserveBytes := allocBytes - byteReserve

	pick := floor
	pickRows, pickTokens, pickBytes := floorRows, floorTokens, floorBytes
	for pick < protectedIdx && (pickRows > reserveRows || pickTokens > reserveTokens || pickBytes > reserveBytes) {
		pickRows -= histTurns[pick].rows
		pickTokens -= histTurns[pick].driverTokens()
		pickBytes -= histTurns[pick].driverBytes()
		pick++
	}

	// Protected latest exchange rows (pending exchange if present, else last turn).
	protectedRows := pendingRows
	if protectedRows <= 0 {
		protectedRows = histTurns[len(histTurns)-1].rows
	}
	// gridWindowCapable (stable_cutoff.go:117-123): require allocRows > 32 and
	// feasible window from floor >= 32 + protectedRows.
	gridCapable := allocRows > prefixGridRowStep && floorRows >= prefixGridRowStep+protectedRows
	if !gridCapable || pick >= len(histTurns) || histTurns[pick].startOrd <= 0 {
		return pick
	}
	anchorOrd := (histTurns[pick].startOrd + prefixGridRowStep/2) / prefixGridRowStep * prefixGridRowStep
	if floor < len(histTurns) && histTurns[floor].startOrd > 0 && anchorOrd <= histTurns[floor].startOrd {
		anchorOrd = (histTurns[floor].startOrd/prefixGridRowStep + 1) * prefixGridRowStep
	}
	anchor := -1
	for i := floor; i < len(histTurns); i++ {
		if histTurns[i].startOrd >= anchorOrd {
			anchor = i
			break
		}
	}
	if anchor <= floor || anchor >= protectedIdx {
		return pick
	}
	anchorRows, anchorTokens, anchorBytes := pendingRows, pendingTokens, pendingBytes
	for i := anchor; i < len(histTurns); i++ {
		anchorRows += histTurns[i].rows
		anchorTokens += histTurns[i].driverTokens()
		anchorBytes += histTurns[i].driverBytes()
	}
	if anchor >= pick {
		// forwardGridAnchorEligible (stable_cutoff.go:127-136).
		if anchor == pick || (anchorRows*3 >= pickRows && anchorTokens*3 >= pickTokens && anchorBytes*3 >= pickBytes) {
			return anchor
		}
		return pick
	}
	// denseGridAnchorEligible (stable_cutoff.go:144-185): dense canonical
	// ordinals across [floor..end), hard-budget satisfaction, and >= half
	// reserve headroom in every dimension (rows, tokens, bytes).
	dense := true
	prevEnd := 0
	for i := floor; i < len(histTurns); i++ {
		t := histTurns[i]
		if t.isSummary || t.isProtectedIntent || t.startOrd <= 0 {
			continue
		}
		if prevEnd > 0 && t.startOrd != prevEnd+1 {
			dense = false
			break
		}
		prevEnd = t.startOrd + max(1, t.rows) - 1
	}
	if !dense || anchorRows > allocRows || anchorTokens > allocTokens || anchorBytes > allocBytes {
		return pick
	}
	retainsHalfReserve := func(limit, reserveLimit, used int) bool {
		if limit <= 0 || used <= reserveLimit {
			return true
		}
		res := limit - reserveLimit
		return (limit - used) >= (res+1)/2
	}
	if retainsHalfReserve(allocRows, reserveRows, anchorRows) &&
		retainsHalfReserve(allocTokens, reserveTokens, anchorTokens) &&
		retainsHalfReserve(allocBytes, reserveBytes, anchorBytes) {
		return anchor
	}
	return pick
}

// pc11ResolveWorkingSetStartOrd mirrors compaction.go:57-61,322 (loadCompactionPage)
// and projection.go:256-289 + stable_cutoff.go:388-412 (applyViewWithSnapshot's
// holdWorkingSet) on the supplied history slice plus the step's pending rows,
// starting from heldWorkOrd (0 after cutoffViewChanged or cutoffRebuilt).
func pc11ResolveWorkingSetStartOrd(turns []pc11HistTurn, heldWorkOrd, nextOrd, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens int) int {
	if len(turns) <= 1 {
		return heldWorkOrd
	}
	wsIdx := 1
	if heldWorkOrd > 0 {
		wsIdx = len(turns)
		for i, ct := range turns {
			if !ct.isSummary && !ct.isProtectedIntent && ct.startOrd >= heldWorkOrd {
				wsIdx = i
				break
			}
		}
	}
	nextWs := pc11AdvanceWorkingSetStartWithPending(turns, wsIdx, pendingRows, pendingTokens, pendingBytes, allocRows, allocTokens)
	if nextWs < len(turns) {
		return turns[nextWs].startOrd
	}
	return nextOrd
}

// pc11MapWorkingSetIndex maps a canonical working-set start ordinal onto the
// current compacted histTurns slice (skipping synthetic summary and protected
// user-intent rows).
func pc11MapWorkingSetIndex(histTurns []pc11HistTurn, wsStartOrd int) int {
	if wsStartOrd <= 0 {
		return min(1, len(histTurns))
	}
	for i, ht := range histTurns {
		if !ht.isSummary && !ht.isProtectedIntent && ht.startOrd >= wsStartOrd {
			return i
		}
	}
	return len(histTurns)
}

// pc11NoteFitWorkingSetOrd mirrors stable_cutoff.go:416-438 (noteFit): when a
// foreground fit drops turns up to heldFitStart, st.work advances to st.fit if
// tighter so subsequent background compaction can summarize what the fit omitted.
func pc11NoteFitWorkingSetOrd(histTurns []pc11HistTurn, heldFitStart, heldWorkOrd int) int {
	for i := max(0, heldFitStart); i < len(histTurns); i++ {
		if !histTurns[i].isSummary && !histTurns[i].isProtectedIntent && histTurns[i].startOrd > 0 {
			if histTurns[i].startOrd > heldWorkOrd {
				return histTurns[i].startOrd
			}
			break
		}
	}
	return heldWorkOrd
}

// pc11ForegroundFitTrigger evaluates the declared foreground request fit gate
// (request_fit.go:107,137-142,212-217):
//   - inputLimit = max(hardCeiling, frameInput + hardCeiling/4)
//   - ceiling = min(inputLimit, physicalResidual)
//   - calibrated = rawInput + ceil(rawInput/10) only when in-memory provider
//     token calibration is active (compaction_token_observation.go:21): false on
//     Boot 1 step 1 and on Boot 2 step 151 after restart.
//   - With MaxTokens <= 0, request_fit.go:139-142 retains history by shrinking
//     output whenever calibrated <= ceiling, even if rawInput > hardCeiling; a
//     history rewrite is authorized ONLY when calibrated > ceiling.
func pc11ForegroundFitTrigger(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
) (triggered bool, targetRoom int) {
	trig, fgBudget, fgReserve := pc11ForegroundFitTriggerCalibrated(
		calibratedActive, frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual,
		0, 0, 0,
	)
	if !trig {
		return false, 0
	}
	return true, max(0, fgBudget-fgReserve)
}

// pc11ForegroundFitTriggerCalibrated evaluates request_fit.go:101-108,131-162
// with independent fixture integer calibration (adding tools into TranscriptEstimate
// before scaling, then applying the +10% composition-change margin). Returns
// (triggered, fgBudget, fgReserve) where fgBudget is the pre-append history
// capacity before subtracting fgReserve.
func pc11ForegroundFitTriggerCalibrated(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
	prevReportedPrompt, prevTranscriptEst, toolsTokens int,
) (triggered bool, fgBudget, fgReserve int) {
	return pc11ForegroundFitTriggerCalibratedWithWindow(
		calibratedActive, frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual,
		0, 0, 0, prevReportedPrompt, prevTranscriptEst, toolsTokens, 0, 0, 0,
	)
}

// pc11EstimateRequestToolCallsSliceDelta computes the exact modelcall.EstimateRequestInput
// (request_budget.go:44-60) tool-call JSON overhead over compaction.EstimateMessagesTokens
// (compaction/tokens.go:148-160) for a scripted tool-call slice.
func pc11EstimateRequestToolCallsSliceDelta(calls []api.ToolCall) int {
	rawTC, err := json.Marshal(calls)
	if err != nil {
		return 0
	}
	compEst := 0
	for _, tc := range calls {
		compEst += tokenest.EstimateDefault(tc.Name)
		if len(tc.Args) > 0 {
			if rawArgs, mErr := json.Marshal(tc.Args); mErr == nil {
				compEst += tokenest.EstimateDefault(string(rawArgs))
			}
		}
	}
	return max(0, tokenest.EstimateDefault(string(rawTC))-compEst)
}

// pc11EstimateToolCallsMarshalBytes returns the exact len(json.Marshal(calls))
// byte count that estimateSingleMessageBytes (canonical_window.go:353-369)
// charges for an assistant tool-call message.
func pc11EstimateToolCallsMarshalBytes(calls []api.ToolCall) int {
	if len(calls) == 0 {
		return 0
	}
	rawTC, err := json.Marshal(calls)
	if err != nil {
		return 1
	}
	return max(1, len(rawTC))
}

// pc11ForegroundFitTriggerCalibratedWithWindow models request_fit.go:95-108,123-162
// and model_metadata.go:200 including:
//   - Registry.RequestBudget calling transcript.Project(req.Messages) before
//     modelcall.EstimateRequestInput (estRawHistDelta adjusts estInputRaw to
//     projected tool results while observed*1.1 uses unprojected curHistDriver),
//   - modelcall.EstimateRequestInput (request_budget.go:44-60) per-message +16
//     and marshaled ToolCalls overhead (budget.Input = max(estInputRaw, observed*1.1)),
//   - MaxTokens <= 0 output-reserve shrinkage (lines 143-147:
//     reserve = max(128, min(reserve, (window - headroom - frameBudgetInput)/4))).
func pc11ForegroundFitTriggerCalibratedWithWindow(
	calibratedActive bool,
	frameInput, curHistDriver, stepNewCap, hardCeiling, physicalResidual int,
	physicalWindow, headroom, outputReserve int,
	prevReportedPrompt, prevTranscriptEst, toolsTokens int,
	frameEstOverhead, histEstOverhead, estRawHistDelta int,
) (triggered bool, fgBudget, fgReserve int) {
	scale := func(x int) int {
		if !calibratedActive || prevReportedPrompt <= 0 || prevTranscriptEst <= 0 {
			return x
		}
		denom := prevTranscriptEst + toolsTokens
		if denom <= 0 || prevReportedPrompt <= denom {
			return x
		}
		return int(int64(x) * int64(prevReportedPrompt) / int64(denom))
	}
	estFrameRaw := frameInput + max(0, frameEstOverhead)
	frameBudgetInput := estFrameRaw
	if calibratedActive {
		// request_fit.go:101-108,133,137: max(EstimateRequestInput(frame), observed*1.1).
		sFrame := scale(frameInput)
		frameBudgetInput = max(estFrameRaw, sFrame+(sFrame+9)/10)
	}
	inputLimit := hardCeiling
	if hardCeiling > 0 {
		inputLimit = max(hardCeiling, frameBudgetInput+hardCeiling/4)
	}
	ceiling := inputLimit
	if physicalWindow > 0 {
		reserve := max(128, min(4096, physicalWindow/8))
		if outputReserve > 0 {
			reserve = min(reserve, outputReserve)
		}
		if availAfterFrame := physicalWindow - headroom - frameBudgetInput; availAfterFrame > 128 {
			reserve = max(128, min(reserve, availAfterFrame/4))
		}
		effectiveResidual := max(0, physicalWindow-headroom-reserve)
		if ceiling <= 0 || effectiveResidual < ceiling {
			ceiling = effectiveResidual
		}
	} else if physicalResidual > 0 && (ceiling <= 0 || physicalResidual < ceiling) {
		ceiling = physicalResidual
	}
	rawInput := frameInput + curHistDriver + stepNewCap
	estInputRaw := rawInput + estRawHistDelta + max(0, frameEstOverhead) + max(0, histEstOverhead)
	calibrated := estInputRaw
	if calibratedActive {
		sRaw := scale(rawInput)
		calibrated = max(estInputRaw, sRaw+(sRaw+9)/10)
	}
	if ceiling > 0 && calibrated > ceiling {
		// request_fit.go:162: capacity = max(1, (ceiling - frameBudget) * fullHistory / max(1, budgetInput - frameBudget)).
		fullHistory := curHistDriver + stepNewCap
		var capacity int
		if calibrated > frameBudgetInput && fullHistory > 0 {
			capacity = max(1, (ceiling-frameBudgetInput)*fullHistory/max(1, calibrated-frameBudgetInput))
		} else {
			effectiveCeiling := ceiling
			if calibratedActive {
				effectiveCeiling = ceiling * 10 / 11
			}
			capacity = max(0, effectiveCeiling-frameInput)
		}
		histReserve := min(max(2048, capacity/16), capacity/4)
		// Subtract stepNewCap so callers dropping from pre-append curHistDriver
		// leave room for stepNewCap within capacity.
		return true, max(0, capacity-stepNewCap), histReserve
	}
	return false, 0, 0
}

// pc11SliceBackgroundPage selects up to pageLimit rows of eligible unprotected
// turns, skipping any isProtectedIntent turn (matching session_reduction.go:22-23,
// where removedCompactionMessages excludes ContextPinned rows while keeping them
// in retained so subsequent unprotected exchanges remain reducible).
func pc11SliceBackgroundPage(
	histTurns []pc11HistTurn,
	curHistDriver, curRows, targetRoom, minRetainedRows, pageLimit, keepRecent int,
) (drops, simRows, droppedNewTokens, droppedNewRows int, exhausted bool) {
	simHist := curHistDriver
	simRows = curRows
	slicedRows := 0
	for i := 0; i < len(histTurns); i++ {
		d := histTurns[i]
		if d.isProtectedIntent {
			// Skip protected user-intent row so it stays in retained without stalling
			// compaction of subsequent unprotected exchanges.
			continue
		}
		if simRows-d.rows < minRetainedRows {
			return drops, simRows, droppedNewTokens, droppedNewRows, true
		}
		if slicedRows >= pageLimit {
			return drops, simRows, droppedNewTokens, droppedNewRows, false
		}
		overTokens := simHist > targetRoom
		overRows := simRows > keepRecent
		if !overTokens && !overRows {
			return drops, simRows, droppedNewTokens, droppedNewRows, true
		}
		simHist -= d.driverTokens()
		simRows -= d.rows
		slicedRows += d.rows
		if !d.isSummary {
			droppedNewTokens += d.driverTokens()
			droppedNewRows += d.rows
		}
		drops++
	}
	return drops, simRows, droppedNewTokens, droppedNewRows, true
}

// pc11DropForegroundFitTurns drops oldest non-protected turns while over
// fgTargetRoom or targetRows, preserving every isProtectedIntent turn, summary
// head, and the latest trailing unprotected exchange.
func pc11DropForegroundFitTurns(
	histTurns []pc11HistTurn,
	curHistDriver, curHistCap, curHistMin, curRows, fgTargetRoom, targetRows, minTailRows int,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount int) {
	return pc11DropForegroundFitTurnsWithReserve(
		histTurns, curHistDriver, curHistCap, curHistMin, curRows, fgTargetRoom, 0, targetRows, minTailRows,
	)
}

// pc11DropForegroundFitTurnsWithReserve models DeterministicFitWithReserve
// (deterministic_fit.go:9,137-220):
//   - Distinguishes minimum drop (newDriver <= fgBudget) from reserve target
//     (newDriver <= max(0, fgBudget - fgReserve)).
//   - With positive canonical startOrd on body turns, aligns the drop to the
//     nearest absolute ordinal multiple of fitDropBlockMessages (32) strictly
//     past minimum, falling back to target when reserve > 0 and the anchor falls
//     short (deterministic_fit.go:140-158,211-218).
//   - Without positive ordinals, rounds upward by relative row position.
//   - Never drops past blockCap (minTailRows body floor), protected intent,
//     summary head, or the last trailing unprotected exchange.
func pc11DropForegroundFitTurnsWithReserve(
	histTurns []pc11HistTurn,
	curHistDriver, curHistCap, curHistMin, curRows, fgBudget, fgReserve, targetRows, minTailRows int,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount int) {
	const fitDropBlockMessages = 32
	// Collect droppable body turn indices (excluding summary head and protected intent).
	droppable := make([]int, 0, len(histTurns))
	bodyRows := 0
	for i, turn := range histTurns {
		if !turn.isProtectedIntent && !turn.isSummary {
			droppable = append(droppable, i)
			bodyRows += turn.rows
		}
	}
	if len(droppable) <= 1 {
		return append([]pc11HistTurn(nil), histTurns...), curHistDriver, curHistCap, curHistMin, curRows, 0
	}
	// Preserve the last trailing unprotected exchange.
	maxDropIdx := len(droppable) - 1
	// Compute minimum drop (to satisfy fgBudget and targetRows) and reserve target.
	simDriver := curHistDriver
	simRows := curRows
	minimum := 0
	for minimum < maxDropIdx {
		t := histTurns[droppable[minimum]]
		overTokens := simDriver > fgBudget
		overRows := simRows > targetRows && simRows-t.rows >= minTailRows
		if !overTokens && !overRows {
			break
		}
		simDriver -= t.fitDriverTokens()
		simRows -= t.rows
		minimum++
	}
	if minimum == 0 {
		return append([]pc11HistTurn(nil), histTurns...), curHistDriver, curHistCap, curHistMin, curRows, 0
	}
	target := minimum
	if fgReserve > 0 {
		reserveBudget := max(0, fgBudget-fgReserve)
		for target < maxDropIdx && simDriver > reserveBudget {
			t := histTurns[droppable[target]]
			simDriver -= t.fitDriverTokens()
			simRows -= t.rows
			target++
		}
	}
	// Compute blockCap (largest drop leaving at least minTailRows body rows).
	blockCap := 0
	remBodyRows := bodyRows
	for blockCap < maxDropIdx {
		r := histTurns[droppable[blockCap]].rows
		if remBodyRows-r < minTailRows {
			break
		}
		remBodyRows -= r
		blockCap++
	}
	chosen := target
	if target < blockCap {
		var blocked int
		targetTurn := histTurns[droppable[target]]
		if targetTurn.startOrd > 0 {
			// Nearest absolute ordinal multiple of 32 strictly past minimum
			// (deterministic_fit.go:144-157).
			anchor := ((targetTurn.startOrd + fitDropBlockMessages/2) / fitDropBlockMessages) * fitDropBlockMessages
			for {
				at := maxDropIdx
				for j := 0; j < maxDropIdx; j++ {
					if ord := histTurns[droppable[j]].startOrd; ord >= anchor && ord > 0 {
						at = j
						break
					}
				}
				if at > minimum || at == maxDropIdx {
					blocked = at
					break
				}
				anchor += fitDropBlockMessages
			}
		} else {
			// Fallback without ordinals: round dropped rows upward to 32-row boundary.
			droppedRows := 0
			for j := 0; j < target; j++ {
				droppedRows += histTurns[droppable[j]].rows
			}
			wantRows := ((droppedRows + fitDropBlockMessages - 1) / fitDropBlockMessages) * fitDropBlockMessages
			blocked = target
			accRows := droppedRows
			for blocked < maxDropIdx && accRows+histTurns[droppable[blocked]].rows <= wantRows {
				accRows += histTurns[droppable[blocked]].rows
				blocked++
			}
		}
		if fgReserve > 0 && blocked < target {
			chosen = target
		} else if blocked > blockCap {
			chosen = blockCap
		} else {
			chosen = max(minimum, blocked)
		}
	}
	// Apply the chosen drop count across droppable indices.
	dropSet := make(map[int]bool, chosen)
	newDriver, newCap, newMin, newRows = curHistDriver, curHistCap, curHistMin, curRows
	for j := 0; j < chosen; j++ {
		idx := droppable[j]
		dropSet[idx] = true
		t := histTurns[idx]
		newDriver -= t.fitDriverTokens()
		newCap -= t.capTokens
		newMin -= t.minTokens
		newRows -= t.rows
	}
	kept = make([]pc11HistTurn, 0, len(histTurns)-chosen)
	for i, turn := range histTurns {
		if !dropSet[i] {
			kept = append(kept, turn)
		}
	}
	return kept, newDriver, newCap, newMin, newRows, chosen
}

// pc11ForegroundFitWithOmissionRefit runs the request_fit.go:457-514 fixed-point
// refit loop: after dropping turns for fgBudget/fgReserve, it recomputes the
// resulting disjoint omission notices and refits if their cost grew, converging
// cleanly without reintroducing already-covered leading ordinals.
func pc11ForegroundFitWithOmissionRefit(
	canonical []pc11HistTurn,
	heldFitStart, leadingChromeRows int,
	visTurns []pc11HistTurn,
	visFitDriver, visCap, visMin, visRows int,
	fgBudget, fgReserve, trimNoticeTokens, priorOmissionBindTok, priorOmissionWireTok, targetRows, minTailRows int,
	counter promptcachesim.UnitCounter,
) (kept []pc11HistTurn, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok int, err error) {
	curOmBind := priorOmissionBindTok
	kept, newDriver, newCap, newMin, newRows = visTurns, visFitDriver, visCap, visMin, visRows
	nextHeld = heldFitStart
	for pass := 0; pass < 4; pass++ {
		// DeterministicFitWithReserve (deterministic_fit.go:30) always deducts
		// contextTrimNotice() when over budget in addition to pinned omission
		// notice references in head (request_fit.go:491-507).
		passBudget := max(0, fgBudget-trimNoticeTokens-curOmBind)
		var dCount int
		k, d, c, m, r, dCount := pc11DropForegroundFitTurnsWithReserve(
			visTurns, visFitDriver, visCap, visMin, visRows, passBudget, fgReserve, targetRows, minTailRows,
		)
		if dCount == 0 {
			return visTurns, visFitDriver, visCap, visMin, visRows, 0, heldFitStart, priorOmissionBindTok, priorOmissionWireTok, nil
		}
		candHeld := pc11AdvanceHeldFitStart(canonical, heldFitStart, dCount)
		intervals := pc11DisjointOmissionIntervals(leadingChromeRows, canonical, candHeld)
		nextOmBind, nextOmWire, omErr := pc11MeasureOmissionNotices(intervals, counter)
		if omErr != nil {
			return nil, 0, 0, 0, 0, 0, 0, 0, 0, omErr
		}
		kept, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok = k, d, c, m, r, dCount, candHeld, nextOmBind, nextOmWire
		if nextOmBind == curOmBind {
			break
		}
		curOmBind = nextOmBind
	}
	return kept, newDriver, newCap, newMin, newRows, droppedCount, nextHeld, omBindTok, omWireTok, nil
}

// pc11ScriptedStepInputRows returns the number of canonical transcript rows
// arriving at the input boundary of coordinator call `step` (verified against
// canonical transcript storage rather than provider message envelopes):
//   - Call 1 receives only the opening user prompt (1 row).
//   - On worker_fanout call 3, call 2's parallel 3-task dispatch yields 1
//     canonical assistant message + 3 distinct tool-result rows (4 rows).
//   - Every other call receives 2 rows: either (assistant tool_use + tool
//     result) from the prior call, or on restart_mid_session call 151, (call
//     150's checkpoint assistant reply + Boot 2's new user prompt).
