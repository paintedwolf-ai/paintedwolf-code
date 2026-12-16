package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func TestPC11DeclaredCompactionTriggerPolicy(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	policy := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         60,
		targetTokensPct:          35,
		pruneProtectTailMessages: 8,
		keepRecentMessages:       16,
		messageSlice:             80,
		summaryMessageTokens:     512,
		sessionMinSavingsTokens:  256,
		minSavingsPct:            25,
	}
	const (
		liveBudget  = 100000
		hardCeiling = 85000
		maxRows     = 256
	)

	// Strictly below 60% threshold (59,999): neither foreground nor background triggers.
	fg, row, pct, bg := pc11DeclaredCompactionTrigger(59999, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fg || row || pct || bg {
		t.Fatalf("below pct threshold: fg=%v row=%v pct=%v bg=%v, want all false", fg, row, pct, bg)
	}
	// Exactly at 60% threshold (60,000) with protected tail only (curRows == 8):
	// pct is true, but background is NOT eligible because curRows <= pruneProtectTailMessages.
	fg, row, pct, bg = pc11DeclaredCompactionTrigger(60000, liveBudget, hardCeiling, 8, 10, maxRows, policy)
	if fg || row || !pct || bg {
		t.Fatalf("at pct with protected tail: fg=%v row=%v pct=%v bg=%v, want pct=true only", fg, row, pct, bg)
	}
	// Exactly at 60% threshold with curRows > 8: background eligible, foreground false.
	fg, row, pct, bg = pc11DeclaredCompactionTrigger(60000, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fg || row || !pct || !bg {
		t.Fatalf("at pct with droppable history: fg=%v row=%v pct=%v bg=%v, want pct=true bg=true", fg, row, pct, bg)
	}
	// Exactly at hard ceiling (85,000): foregroundFit false; at 85,001: foregroundFit true.
	fgAt, _, _, _ := pc11DeclaredCompactionTrigger(hardCeiling, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	fgOver, _, _, _ := pc11DeclaredCompactionTrigger(hardCeiling+1, liveBudget, hardCeiling, 20, 22, maxRows, policy)
	if fgAt || !fgOver {
		t.Fatalf("hard ceiling boundary: at=%v over=%v, want false/true", fgAt, fgOver)
	}
	// Row bound: at maxRows (256) false, above maxRows (257) true.
	_, rowAt, _, bgAt := pc11DeclaredCompactionTrigger(10000, liveBudget, hardCeiling, 254, 256, maxRows, policy)
	_, rowOver, _, bgOver := pc11DeclaredCompactionTrigger(10000, liveBudget, hardCeiling, 255, 257, maxRows, policy)
	if rowAt || bgAt || !rowOver || !bgOver {
		t.Fatalf("row bound boundary: at=(%v,%v) over=(%v,%v)", rowAt, bgAt, rowOver, bgOver)
	}

	// Scheduling vs adoption:
	// 1. Protected/recent tail (curRows <= keepRecentMessages) must never be dropped,
	//    even when targetRoom == 0.
	protectedOnly := []pc11HistTurn{{capTokens: 1000, rows: 8}, {capTokens: 1000, rows: 8}}
	if _, adopt := pc11EvaluateBackgroundAdoption(protectedOnly, 2000, 16, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when only protected/recent rows remain")
	}
	// 2. Prior summary + insufficient newly eligible non-summary tokens (< summary + min_savings)
	//    must NOT justify repeated compaction.
	priorSummaryChurn := []pc11HistTurn{
		{capTokens: 512, rows: 1, isSummary: true},
		{capTokens: 400, rows: 2},
		{capTokens: 1000, rows: 16},
	}
	if _, adopt := pc11EvaluateBackgroundAdoption(priorSummaryChurn, 1912, 19, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when replacing prior summary with < summary+min_savings new tokens")
	}
	// 3. Row-triggered adoption must strictly reduce rows after adding the 2-row
	//    compaction replacement (user checkpoint bridge + assistant summary).
	noRowRelief := []pc11HistTurn{{capTokens: 200, rows: 2}, {capTokens: 1000, rows: 16}}
	if _, adopt := pc11EvaluateBackgroundAdoption(noRowRelief, 1200, 18, 10000, true, policy); adopt {
		t.Fatal("expected row-triggered adoption refused when simRows+2 == curRows")
	}
	// 4. When newly eligible non-summary tokens meet summary + min_savings above keepRecentMessages,
	//    adoption is justified.
	justifiedTurns := []pc11HistTurn{
		{capTokens: 500, rows: 2},
		{capTokens: 500, rows: 2},
		{capTokens: 1000, rows: 16},
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(justifiedTurns, 2000, 20, 500, false, policy); !adopt || drops != 2 {
		t.Fatalf("expected justified background adoption of 2 turns, got drops=%d adopt=%v", drops, adopt)
	}
	// 5. Initial message_slice=80 page stops at 40 two-row turns when savings floor is met.
	longTurns := make([]pc11HistTurn, 130) // 260 rows (> maxRows 256)
	for i := range longTurns {
		longTurns[i] = pc11HistTurn{capTokens: 200, rows: 2}
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(longTurns, 26000, 260, 50000, true, policy); !adopt || drops != 40 {
		t.Fatalf("expected initial message_slice=80 page to drop 40 two-row turns, got drops=%d adopt=%v", drops, adopt)
	}
	// 6. Prior summary (2 replacement rows) + whole 2-row exchanges boundary:
	//    2 + 39*2 = 80 <= 80, while 2 + 40*2 = 82 > 80 -> drops 40 turns (80 rows).
	summaryPlusExchanges := make([]pc11HistTurn, 0, 130)
	summaryPlusExchanges = append(summaryPlusExchanges, pc11HistTurn{capTokens: 512, rows: pc11CompactionReplacementRows, isSummary: true})
	for i := 0; i < 129; i++ {
		summaryPlusExchanges = append(summaryPlusExchanges, pc11HistTurn{capTokens: 200, rows: 2})
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(summaryPlusExchanges, 512+129*200, pc11CompactionReplacementRows+129*2, 50000, true, policy); !adopt || drops != 40 {
		t.Fatalf("expected prior summary + whole exchanges boundary to drop 40 turns (80 rows), got drops=%d adopt=%v", drops, adopt)
	}
	// 6b. Whole-exchange extension across message_slice=80 (session_reduction.go:127-129):
	//     2 (summary) + 1 (ckptReply) + 38*2 (76) = 79 < 80 -> admits 1 more whole 2-row
	//     exchange to 81 rows (41 turns dropped) rather than splitting an assistant/tool pair.
	oddBoundary := make([]pc11HistTurn, 0, 130)
	oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 512, rows: pc11CompactionReplacementRows, isSummary: true})
	oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 200, rows: 1}) // standalone checkpoint reply
	for i := 0; i < 128; i++ {
		oddBoundary = append(oddBoundary, pc11HistTurn{capTokens: 200, rows: 2})
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(oddBoundary, 512+129*200, 3+128*2, 50000, true, policy); !adopt || drops != 41 {
		t.Fatalf("expected 79<80 odd boundary to extend across whole 2-row exchange (41 turns / 81 rows), got drops=%d adopt=%v", drops, adopt)
	}
	// 7. Initial page growth when first 80-row prefix is below absolute+25% savings:
	//    40 two-row turns * 15 tok = 600 < 768 -> page doubles to 160 rows (80 turns = 1200;
	//    1200-512=688 >= max(256, 300)) and adopts for BOTH pct-triggered and row-triggered!
	tinyTurns := make([]pc11HistTurn, 100) // 200 rows, 15 tok/turn
	for i := range tinyTurns {
		tinyTurns[i] = pc11HistTurn{capTokens: 15, rows: 2}
	}
	if drops, adopt := pc11EvaluateBackgroundAdoption(tinyTurns, 1500, 200, 100, false, policy); !adopt || drops != 80 {
		t.Fatalf("expected page growth from 80->160 rows when initial prefix < savings floor, got drops=%d adopt=%v", drops, adopt)
	}
	// Even on rowTriggered, first page failing savings floor MUST grow (not bypass savings on page 1).
	if drops, adopt := pc11EvaluateBackgroundAdoption(tinyTurns, 1500, 200, 50000, true, policy); !adopt || drops != 80 {
		t.Fatalf("expected rowTriggered page growth from 80->160 rows when first page fails savings, got drops=%d adopt=%v", drops, adopt)
	}
	// 7b. Row-triggered exhausted page with row relief (simRows+2 < curRows) but
	//     inadequate token savings MUST NOT adopt (session_reduction.go:34-37,64-80).
	tinyExhausted := make([]pc11HistTurn, 40) // 80 rows, 10 tok/turn = 400 < 512 summary
	for i := range tinyExhausted {
		tinyExhausted[i] = pc11HistTurn{capTokens: 10, rows: 2}
	}
	if _, adopt := pc11EvaluateBackgroundAdoption(tinyExhausted, 400, 80, 50000, true, policy); adopt {
		t.Fatal("expected row-triggered exhausted page with inadequate token savings not to adopt")
	}
	// 8. Protected leading human opener (LatestUserRequestID, e.g. direct_claude
	//    messages[0] with root AGENTS.md = 1056 tokens) must NEVER be dropped by
	//    background compaction even when it alone exceeds summary + min_savings.
	protectedOpenerOnly := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 400, rows: 16},
	}
	if _, adopt := pc11EvaluateBackgroundAdoptionBounded(protectedOpenerOnly, 1, 1456, 17, 0, false, policy); adopt {
		t.Fatal("expected background adoption refused when only the protected leading opener precedes wsStart")
	}

	// Percentage-only failure (40% dominates 256 absolute minimum):
	// 800 input - 512 summary = 288 saved (>= 256 absolute, but < ceil(800*40/100)=320).
	pct40 := policy
	pct40.minSavingsPct = 40
	if pc11MeetsCompactionSavingsFloor(800, pct40) {
		t.Fatal("expected 800 tokens (288 saved) to fail 40% savings floor despite meeting 256 absolute minimum")
	}
	// Estimated 25% lower bound dominates low absolute minimum (64) and lower configured pct (10%):
	// 680 - 512 = 168 saved (>= 64 absolute and >= 10%, but < ceil(680*25/100)=170 -> fails);
	// 684 - 512 = 172 saved (>= ceil(684*25/100)=171 -> passes).
	est25 := policy
	est25.sessionMinSavingsTokens = 64
	est25.minSavingsPct = 10
	if pc11MeetsCompactionSavingsFloor(680, est25) {
		t.Fatal("expected 680 tokens (168 saved) to fail estimated 25% floor despite meeting 64 absolute minimum")
	}
	if !pc11MeetsCompactionSavingsFloor(684, est25) {
		t.Fatal("expected 684 tokens (172 saved) to pass estimated 25% floor")
	}

	// Negative control: premature / extra history cut on warm step 15 where no cut
	// is authorized must be rejected on both direct_claude and automatic_prefix.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	manifest, err := lookupAllowanceManifest(manifests, "review_short", "131k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int { return max(1, len(s)/4) })
	winSpec := host48WindowSpec{ID: "131k_auto", WindowTokens: 131072, WindowSource: compaction.WindowSourceAuto}
	for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
		t.Run("premature_extra_cut_rejected/"+routeKind, func(t *testing.T) {
			modelID := "claude-sonnet-4-6"
			if routeKind == "automatic_prefix" {
				modelID = "gpt-5.4"
			}
			profile := resolvePairedReplayProfile(routeKind, modelID, sched)
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest("review_short", winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
			if plan.authorizedCutCount != 0 {
				t.Fatalf("review_short/131k_auto authorizedCutCount = %d, want 0", plan.authorizedCutCount)
			}
			turnFn := pc11PlanCoordTurnTokenLookup(plan)
			clean := makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, true, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, pc11SyntheticMutator{})
			prematureCut := makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, true, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, pc11SyntheticMutator{
				mutateHistory: func(step int, h []string) []string {
					if step >= 15 && len(h) > 4 {
						// Drop oldest 4 turns prematurely without an authorized cut.
						return append([]string{"[summary] premature cut"}, h[4:]...)
					}
					return h
				},
			})
			cleanRep := evaluatePC11ReferenceCeilingWithPlan(clean, winSpec, routeKind, plan, sched, counter)
			if !cleanRep.Passed {
				t.Fatalf("clean control failed unexpectedly: %+v", cleanRep.Violations)
			}
			cutRep := evaluatePC11ReferenceCeilingWithPlan(prematureCut, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, cleanRep.Allowed, cutRep.Allowed)
			if cutRep.Passed {
				t.Fatalf("expected premature/extra cut at step 15 to fail gate on %s", routeKind)
			}
			if !hasPC11Violation(cutRep.Violations, "I12", "missing_tier_hit", 15) {
				t.Fatalf("expected I12/missing_tier_hit at step 15 on %s, got %+v", routeKind, cutRep.Violations)
			}
		})
	}
}

// TestPC11WorkingSetAndForegroundFitPolicy verifies the declared active
// working-set allocation/reserve advance (working_set.go, stable_cutoff.go),
// foreground fit +10% calibration margin (request_fit.go), and restart-after-
// compaction cutoff rebuild (authorized ONLY when Boot 1 compacted).
func TestPC11WorkingSetAndForegroundFitPolicy(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	pc11InstallScopedAnchorRegistry(t)
	// 1. Active working-set allocation holds cutoff while within (rows, tokens)
	//    and advances by lessReserve() once exceeded.
	wsRows, wsTokens := pc11ActiveWorkingSetAlloc(24576, 24576, 8601)
	if wsRows != 128 || wsTokens != 16384 {
		t.Fatalf("32k_auto working-set alloc = (%d,%d), want (128,16384)", wsRows, wsTokens)
	}
	turns := make([]pc11HistTurn, 10)
	turns[0] = pc11HistTurn{capTokens: 20, rows: 1}
	for i := 1; i < len(turns); i++ {
		turns[i] = pc11HistTurn{capTokens: 400, rows: 2}
	}
	if got := pc11AdvanceWorkingSetStart(turns, 1, 128, 16384); got != 1 {
		t.Fatalf("working-set within alloc advanced to %d, want held 1", got)
	}
	if got := pc11AdvanceWorkingSetStart(turns, 1, 128, 3000); got <= 1 {
		t.Fatalf("working-set over token alloc stayed at %d, want >1", got)
	}

	// 2. Foreground fit +10% calibration margin, expanded inputLimit, and reboot calibration reset:
	//    (a) Warm turn calibrated boundary:
	//        raw=22341 -> 22341+2235=24576 <= 24576 (no fit);
	//        raw=22342 -> 22342+2235=24577 > 24576 (fit triggered).
	if trig, _ := pc11ForegroundFitTrigger(true, 15000, 7000, 341, 24576, 24576); trig {
		t.Fatal("expected calibrated 24576 == ceiling not to trigger foreground fit")
	}
	if trig, targetRoom := pc11ForegroundFitTrigger(true, 15000, 7000, 342, 24576, 24576); !trig || targetRoom <= 0 {
		t.Fatalf("expected calibrated 24577 > ceiling to trigger foreground fit with positive targetRoom, got trig=%v targetRoom=%d", trig, targetRoom)
	}
	//    (a2) request_fit.go:107 max(EstimateRequestInput, observed*1.1) exact
	//         1-token boundary where raw EstimateRequestInput strictly wins over
	//         observed*1.1 calibration (17943*1.1=19738 <= 20889):
	//         - estInputRaw = 17943 + 51 + 2895 = 20889 <= 20889 -> NO fit,
	//         - estInputRaw = 17943 + 51 + 2896 = 20890 >  20889 -> fit triggered.
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7443, 10325, 175, 20889, 27648, 32768, 1024, 4096,
		17700, 14000, 3690, 51, 2895, 0,
	); trig {
		t.Fatalf("at exact raw floor boundary (estInputRaw=20889 <= 20889, observed*1.1=19738), must not trigger fit")
	}
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7443, 10325, 175, 20889, 27648, 32768, 1024, 4096,
		17700, 14000, 3690, 51, 2896, 0,
	); !trig {
		t.Fatalf("at raw floor boundary+1 (estInputRaw=20890 > 20889, observed*1.1=19738), request_fit.go:107 max must trigger fit")
	}
	//    (a2b) model_metadata.go:200 (Registry.RequestBudget) runs transcript.Project
	//          before EstimateRequestInput, so spliced view.Messages excess (estRawHistDelta < 0)
	//          applies to observed*1.1 (request_fit.go:103) but NOT to raw estInputRaw:
	//          unprojected raw would be 18606 + 2716 = 21322 > 20889, while projected
	//          estInputRaw = 21322 - 663 = 20659 <= 20889 and observed*1.1 = 20467 <= 20889.
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7410, 11021, 175, 20889, 27648, 32768, 1024, 4096,
		17586, 14091, 3629, 51, 2665, -663,
	); trig {
		t.Fatalf("model_metadata.go:200 projected estInputRaw (20659 <= 20889) must not trigger fit despite unprojected 21322 > 20889")
	}
	if trig, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
		true, 7410, 11021, 175, 20889, 27648, 32768, 1024, 4096,
		17586, 14091, 3629, 51, 2665, 0,
	); !trig {
		t.Fatalf("without spliced projection delta (estInputRaw=21322 > 20889), raw floor must trigger fit")
	}
	//    (a3) Per-turn EstimateRequestInput tool-call deltas cover all scripted
	//         non-read shapes (request_tools, 3-way task fanout, update_progress,
	//         write command, recall index/record) and return 0 for plain turns.
	if d := pc11ScriptedCoordinatorTurnReqEstTCDelta("restart_mid_session", "32k_auto", 1, 300, 0); d != 0 {
		t.Fatalf("step 1 plain opener must have 0 tool-call delta, got %d", d)
	}
	if d := pc11ScriptedCoordinatorTurnReqEstTCDelta("restart_mid_session", "32k_auto", 151, 300, 0); d != 0 {
		t.Fatalf("restart step 151 plain checkpoint/prompt must have 0 tool-call delta, got %d", d)
	}
	wfReqTools := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 2, 5, 0)
	wfFanout3 := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 3, 5, 0)
	wfProg := pc11ScriptedCoordinatorTurnReqEstTCDelta("worker_fanout", "32k_auto", 5, 5, 0)
	implWrite := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 297, 300, 0)
	implProg := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 298, 300, 0)
	implRecIdx := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 299, 300, 0)
	implRecBody := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", 300, 300, 0)
	if wfReqTools <= 0 || wfFanout3 <= wfReqTools || wfProg <= 0 || implWrite <= 0 || implProg <= 0 || implRecIdx <= 0 || implRecBody <= 0 {
		t.Fatalf("expected positive per-turn tool-call deltas (fanout3 > single call): reqTools=%d fanout3=%d wfProg=%d write=%d implProg=%d recIdx=%d recBody=%d",
			wfReqTools, wfFanout3, wfProg, implWrite, implProg, implRecIdx, implRecBody)
	}
	//    (b) Expanded inputLimit with MaxTokens <= 0 (request_fit.go:137-142):
	//        frame=19000, history=1200, new=100, hard=20000, residual=30000 ->
	//        raw=20300 > hard(20000), but inputLimit=max(20000, 19000+5000)=24000,
	//        ceiling=min(24000,30000)=24000, calibrated=22330 <= 24000 -> NO rewrite!
	if trig, _ := pc11ForegroundFitTrigger(true, 19000, 1200, 100, 20000, 30000); trig {
		t.Fatal("expected rawInput > hard with calibrated <= expanded ceiling not to authorize a rewrite")
	}
	//    (c) Cold/post-reboot calibration inactive (Boot 1 step 1 / Boot 2 step 151):
	//        raw=22500 <= ceiling(24576) does NOT apply +10% margin -> NO rewrite.
	if trig, _ := pc11ForegroundFitTrigger(false, 15000, 7000, 500, 24576, 24576); trig {
		t.Fatal("expected uncalibrated first call (Boot 1 / Boot 2) with raw <= ceiling not to trigger foreground fit")
	}
	//    (d) Post-fit targetRoom must satisfy calibrated <= ceiling both when
	//        re-evaluating the fitted turn itself AND on the next turn after
	//        accruing the prior exchange into history (histReserve headroom).
	const stepTok = 380
	if trig, targetRoom := pc11ForegroundFitTrigger(true, 15733, 4800, stepTok, 20889, 24576); !trig {
		t.Fatal("expected calibrated overage to trigger foreground fit")
	} else {
		if sameTurnTrig, _ := pc11ForegroundFitTrigger(true, 15733, targetRoom, stepTok, 20889, 24576); sameTurnTrig {
			t.Fatalf("post-fit targetRoom=%d still triggered foreground fit on the same turn", targetRoom)
		}
		if nextTurnTrig, _ := pc11ForegroundFitTrigger(true, 15733, targetRoom+stepTok, stepTok, 20889, 24576); nextTurnTrig {
			t.Fatalf("post-fit targetRoom=%d+%d triggered foreground fit immediately on next turn (insufficient reserve headroom)", targetRoom, stepTok)
		}
	}
	//    (e) Protected-intent preservation in BOTH foreground fit and compaction pages:
	//        - Foreground fit with ONLY protected turns drops 0 (no rewrite authorized).
	//        - Foreground fit with protected opener + non-protected turns preserves opener.
	//        - Interior protected intent (Boot 2 user prompt after unprotected checkpoint)
	//          is skipped and preserved in retained while subsequent unprotected exchanges
	//          remain reducible (matching session_reduction.go:22-23).
	onlyProtected := []pc11HistTurn{
		{capTokens: 2000, rows: 1, isProtectedIntent: true},
		{capTokens: 2000, rows: 1, isProtectedIntent: true},
	}
	if _, _, _, _, _, dropped := pc11DropForegroundFitTurns(onlyProtected, 4000, 4000, 4000, 2, 100, 256, 8); dropped != 0 {
		t.Fatalf("foreground fit dropped %d of protected-only turns, want 0", dropped)
	}
	openerPlusOneTrailing := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 500, rows: 2},
	}
	keptOne, _, _, _, _, droppedOne := pc11DropForegroundFitTurns(openerPlusOneTrailing, 1556, 1556, 1556, 3, 500, 256, 8)
	if droppedOne != 0 || len(keptOne) != 2 {
		t.Fatalf("foreground fit with protected opener + single trailing exchange must drop 0 even when targetRoom < opener: dropped=%d kept=%+v", droppedOne, keptOne)
	}
	//    (e2) Compaction checkpoint head (isSummary=true) stays preserved during
	//         foreground fit (matching deterministic_fit.go:20,71-84 splitCompactionCheckpointHead)
	//         while still counting toward budget; oldest unprotected body turns drop first.
	summaryPlusBody := []pc11HistTurn{
		{capTokens: 1000, bindingTokens: 1000, rows: pc11CompactionReplacementRows, isSummary: true},
		{capTokens: 400, bindingTokens: 350, rows: 2},
		{capTokens: 400, bindingTokens: 350, rows: 2},
	}
	keptSum, drvSum, _, _, _, droppedSum := pc11DropForegroundFitTurns(summaryPlusBody, 1700, 1800, 1800, 6, 1400, 256, 8)
	if droppedSum != 1 || len(keptSum) != 2 || !keptSum[0].isSummary || drvSum != 1350 {
		t.Fatalf("foreground fit must preserve summary head and drop oldest body turn using bindingTokens: dropped=%d drv=%d kept=%+v", droppedSum, drvSum, keptSum)
	}
	//    (f) Background compaction BudgetTokens (compaction.go:76) scales history-only
	//        workingEst using independent integer arithmetic (ratio floored at 1,
	//        integer truncation for nonintegral ratios) when calibrated, or adds
	//        clamped cold-start reserve on cold start / post-reboot.
	if got := pc11BackgroundBudgetTokens(false, 4000, 0, 0, 24576); got != 4000+24576*25/100 {
		t.Fatalf("cold-start BudgetTokens = %d, want %d", got, 4000+24576*25/100)
	}
	if got := pc11BackgroundBudgetTokens(true, 40000, 60000, 50000, 98304); got != 48000 {
		t.Fatalf("calibrated BudgetTokens = %d, want 48000 (40000 * 60000 / 50000)", got)
	}
	if got := pc11BackgroundBudgetTokens(true, 1000, 1234, 1001, 98304); got != 1232 {
		t.Fatalf("nonintegral ratio BudgetTokens = %d, want 1232 (trunc(1000*1234/1001))", got)
	}
	if got := pc11BackgroundBudgetTokens(true, 40000, 45000, 50000, 98304); got != 40000 {
		t.Fatalf("calibrated BudgetTokens with reported < transcript must floor ratio at 1: got %d, want 40000", got)
	}
	//    (g) Per-turn OpenAI tool-call framing delta: 0 on opener and restart Boot 2
	//        (checkpoint assistant + user prompt have no tool calls), 3x on fanout step 3,
	//        and preserved accurately through pc11VisibleTurns across drops.
	sampleOcc := pc11ScriptedOccurrenceSizes{openaiToolCallDelta: 23}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("restart_mid_session", 1, 300, sampleOcc); got != 0 {
		t.Fatalf("opener oaiToolExtra = %d, want 0", got)
	}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("restart_mid_session", 151, 300, sampleOcc); got != 0 {
		t.Fatalf("restart Boot 2 (step 151) oaiToolExtra = %d, want 0 (no tool calls)", got)
	}
	if got := pc11ScriptedCoordinatorTurnOAIToolExtra("worker_fanout", 3, 5, sampleOcc); got != 69 {
		t.Fatalf("worker_fanout step 3 oaiToolExtra = %d, want 69 (3*23)", got)
	}
	visWithReboot := []pc11HistTurn{
		{capTokens: 20, oaiToolExtra: 0, rows: 1, isProtectedIntent: true},
		{capTokens: 200, oaiToolExtra: 23, rows: 2},
		{capTokens: 30, oaiToolExtra: 0, rows: 1}, // Boot 1 checkpoint assistant (no tool calls)
		{capTokens: 25, oaiToolExtra: 0, rows: 1, isProtectedIntent: true},
	}
	if _, _, _, _, _, _, _, extra := pc11VisibleTurns(visWithReboot, 2, 0, 0); extra != 0 {
		t.Fatalf("pc11VisibleTurns after dropping tool turn and keeping checkpoint+Boot2 = %d, want 0", extra)
	}
	//    (h) Absolute ordinal-grid anchor vs relative position rounding
	//        (deterministic_fit.go:137-220):
	//        - With non-aligned startOrd=20 (30 turns of 2 rows: ords 20..78), minimum=2
	//          (drop to fit budget) and target=3 (ord=26 -> nearest multiple of 32 is 32,
	//          at turn index 6), whereas position-rounding without ordinals rounds 6 rows
	//          up to 32 rows (index 16).
	//        - When fgReserve > 0 and nearest ordinal anchor falls below target (ord=36 ->
	//          nearest multiple 32 < target), fallback keeps target (never under-dropping).
	ordTurns := make([]pc11HistTurn, 30)
	noOrdTurns := make([]pc11HistTurn, 30)
	for i := range ordTurns {
		ordTurns[i] = pc11HistTurn{capTokens: 100, fitBindingTokens: 100, startOrd: 20 + i*2, rows: 2}
		noOrdTurns[i] = pc11HistTurn{capTokens: 100, fitBindingTokens: 100, startOrd: 0, rows: 2}
	}
	_, _, _, _, _, droppedOrd := pc11DropForegroundFitTurnsWithReserve(ordTurns, 3000, 3000, 3000, 60, 2800, 100, 256, 16)
	_, _, _, _, _, droppedNoOrd := pc11DropForegroundFitTurnsWithReserve(noOrdTurns, 3000, 3000, 3000, 60, 2800, 100, 256, 16)
	if droppedOrd != 6 || droppedNoOrd != 16 {
		t.Fatalf("ordinal grid vs position rounding: got droppedOrd=%d droppedNoOrd=%d, want 6 and 16", droppedOrd, droppedNoOrd)
	}
	// Reserve fallback: target=8 (ord=36 -> nearest multiple 32 is index 6 < target=8),
	// so with fgReserve > 0 it must fall back to target=8 rather than under-dropping to 6.
	_, _, _, _, _, droppedFallback := pc11DropForegroundFitTurnsWithReserve(ordTurns, 3000, 3000, 3000, 60, 2800, 600, 256, 16)
	if droppedFallback != 8 {
		t.Fatalf("ordinal grid reserve fallback: got dropped=%d, want 8 (target)", droppedFallback)
	}
	//    (i) Split-range disjoint omission intervals flanking pinned opener (ord 3)
	//        with leading chrome rows (ord 1-2) (request_fit.go:338-341,457-514).
	splitCanonical := []pc11HistTurn{
		{startOrd: 3, rows: 1, isProtectedIntent: true},
		{startOrd: 4, rows: 2},
		{startOrd: 6, rows: 2},
		{startOrd: 8, rows: 2},
		{startOrd: 10, rows: 2},
		{startOrd: 12, rows: 2},
		{startOrd: 14, rows: 2},
		{startOrd: 16, rows: 2},
	}
	splitIntervals := pc11DisjointOmissionIntervals(2, splitCanonical, 7)
	if len(splitIntervals) != 2 || splitIntervals[0] != [2]int64{1, 2} || splitIntervals[1] != [2]int64{4, 15} {
		t.Fatalf("disjoint omission intervals = %v, want [[1 2] [4 15]]", splitIntervals)
	}
	// Retiring heldFitStart=0 on background adoption clears omission intervals.
	if cleared := pc11DisjointOmissionIntervals(0, splitCanonical, 0); len(cleared) != 0 {
		t.Fatalf("expected 0 omission intervals after adoption reset, got %v", cleared)
	}
	//    (j) Rendered compaction replacement derives from actual dropped scripted turns
	//        and carries prior continuation forward across two successive distinct pages
	//        (continuation_render.go:15-23, session_reduction.go:54-64,143-173).
	contCounter := promptcachesim.NewFixtureCounter("pc11-cont-char4", func(s string) int { return max(1, len(s)/4) })
	page1Turns := []pc11HistTurn{
		{capTokens: 380, bindingTokens: 356, startOrd: 4, readIdx: 1, rows: 2},
		{capTokens: 380, bindingTokens: 356, startOrd: 6, readIdx: 2, rows: 2},
	}
	cont1, smallBind, _, smallWire, contErr := pc11RenderScriptedCompactionReplacement(24576, nil, page1Turns, contCounter)
	testutil.FailErr(t, "render page 1 continuation", contErr)
	if cont1.ThroughOrd != 7 || cont1.RemovedRows != 4 || cont1.Reason != "references_only" || len(cont1.Sources) != 4 {
		t.Fatalf("page 1 continuation metadata mismatch: %+v", cont1)
	}
	page2Turns := make([]pc11HistTurn, 0, 11)
	page2Turns = append(page2Turns, pc11HistTurn{capTokens: smallWire, bindingTokens: smallBind, rows: pc11CompactionReplacementRows, isSummary: true})
	for i := 3; i <= 12; i++ {
		page2Turns = append(page2Turns, pc11HistTurn{capTokens: 380, bindingTokens: 356, startOrd: 4 + (i-1)*2, readIdx: i, rows: 2})
	}
	cont2, largeBind, _, largeWire, contErr := pc11RenderScriptedCompactionReplacement(98304, cont1, page2Turns, contCounter)
	testutil.FailErr(t, "render page 2 continuation", contErr)
	if cont2.ThroughOrd != 27 || cont2.RemovedRows != 24 || len(cont2.Sources) != 24 {
		t.Fatalf("page 2 continuation must merge prior sources and advance ThroughOrd/RemovedRows: %+v", cont2)
	}
	if largeBind <= smallBind || largeWire <= smallWire {
		t.Fatalf("rendered continuation cost must vary with accumulated sources: page1=(%d,%d) page2=(%d,%d)",
			smallBind, smallWire, largeBind, largeWire)
	}
	//    (k) Per-read handles and source coverage grow across digit transitions
	//        (read#9 -> read#10 -> read#100) in canonical and projected forms.
	_, raw9, readErr := pc11ProjectCommandResultBlocksForRead("call_009", "pkg/mod009.go", "package p\nfunc f(){}\n", 9)
	testutil.FailErr(t, "read#9", readErr)
	_, raw100, readErr := pc11ProjectCommandResultBlocksForRead("call_100", "pkg/mod100.go", "package p\nfunc f(){}\n", 100)
	testutil.FailErr(t, "read#100", readErr)
	if !strings.Contains(raw9, "[read#9 pkg/mod009.go:1-2]") || !strings.Contains(raw100, "[read#100 pkg/mod100.go:1-2]") || len(raw100) <= len(raw9) {
		t.Fatalf("per-read handle/coverage transition failed: len9=%d len100=%d", len(raw9), len(raw100))
	}
	//    (l) Per-step module/handle/callID parameters across digit transitions and
	//        restart_mid_session skipping mod150 (host_48cell_matrix_test.go:1524-1544).
	if cid, path, modIdx, readIdx, ok := pc11ScriptedModReadParams("restart_mid_session", 150, 300); !ok || cid != "call_rb_149" || path != "pkg/mod149.go" || modIdx != 149 || readIdx != 149 {
		t.Fatalf("restart step 150 params = (%q,%q,%d,%d,%v), want (call_rb_149,pkg/mod149.go,149,149,true)", cid, path, modIdx, readIdx, ok)
	}
	if _, _, _, _, ok := pc11ScriptedModReadParams("restart_mid_session", 151, 300); ok {
		t.Fatal("restart step 151 (checkpoint + Boot 2) must skip mod150")
	}
	if cid, path, modIdx, readIdx, ok := pc11ScriptedModReadParams("restart_mid_session", 152, 300); !ok || cid != "call_rb_151" || path != "pkg/mod151.go" || modIdx != 151 || readIdx != 150 {
		t.Fatalf("restart step 152 params = (%q,%q,%d,%d,%v), want (call_rb_151,pkg/mod151.go,151,150,true)", cid, path, modIdx, readIdx, ok)
	}
	boot2Cont, _, _, _, boot2ContErr := pc11RenderScriptedCompactionReplacement(
		24576, nil, []pc11HistTurn{{capTokens: 200, bindingTokens: 180, startOrd: 302, modIdx: 151, readIdx: 150, rows: 2}}, contCounter,
	)
	testutil.FailErr(t, "render boot2 continuation", boot2ContErr)
	if len(boot2Cont.Sources) != 2 || boot2Cont.Sources[1].Command != "cat pkg/mod151.go" || len(boot2Cont.Sources[1].Handles) != 2 || boot2Cont.Sources[1].Handles[0] != "read#150" {
		t.Fatalf("restart Boot 2 continuation must carry mod151 command with read#150 handle: %+v", boot2Cont.Sources)
	}
	//    (m) Binding first trim with split omission notices refit (request_fit.go:457-514):
	//        when pass 1 drops 1 turn leaving exactly fgBudget, adding the newly formed
	//        split notices ([1..2] and [4..5], ~140+ tokens) shrinks budget on pass 2 and
	//        forces an additional turn to be dropped; with leadingChromeRows=0 (post-adoption),
	//        [1..2] is never reintroduced.
	refitTurns := []pc11HistTurn{
		{capTokens: 20, fitBindingTokens: 20, startOrd: 3, rows: 1, isProtectedIntent: true},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 4, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 6, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 8, rows: 2},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 10, rows: 2},
	}
	// Without split notices, fgBudget=920 (trim=0, priorOm=0) drops 1 turn (1220 -> 920).
	// With split notices ([1..2] + [4..5] >= 100 tok), pass 2 shrinks budget to <= 820,
	// forcing a 2nd turn to be dropped (1220 -> 620).
	_, _, _, _, _, refitDropped, refitHeld, refitOmBind, _, refitErr := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 2,
		refitTurns, 1220, 1220, 1220, 9,
		920, 0, 0, 0, 0, 256, 2,
		contCounter,
	)
	testutil.FailErr(t, "foreground fit omission refit", refitErr)
	if refitDropped < 2 || refitOmBind <= 0 {
		t.Fatalf("split omission notice refit must force >=2 drops (got dropped=%d held=%d omBind=%d)", refitDropped, refitHeld, refitOmBind)
	}
	// No-progress fit (only protected opener + 1 trailing exchange visible under
	// a nonempty held cutoff) must preserve BOTH priorOmissionBindTok and priorOmissionWireTok.
	noProgVis := []pc11HistTurn{
		{capTokens: 20, fitBindingTokens: 20, startOrd: 3, rows: 1, isProtectedIntent: true},
		{capTokens: 300, fitBindingTokens: 300, startOrd: 10, rows: 2},
	}
	_, _, _, _, _, noProgDrop, noProgHeld, noProgBind, noProgWire, noProgErr := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 4, 2,
		noProgVis, 320, 320, 320, 3,
		100, 0, 0, 148, 152, 256, 2,
		contCounter,
	)
	testutil.FailErr(t, "no-progress fit preserves prior omission notice", noProgErr)
	if noProgDrop != 0 || noProgHeld != 4 || noProgBind != 148 || noProgWire != 152 {
		t.Fatalf("no-progress fit must preserve prior omission costs: drop=%d held=%d bind=%d wire=%d, want 0/4/148/152",
			noProgDrop, noProgHeld, noProgBind, noProgWire)
	}
	// Post-adoption (leadingChromeRows=0) must never reintroduce [1..2].
	postAdoptIvs := pc11DisjointOmissionIntervals(0, refitTurns, refitHeld)
	for _, iv := range postAdoptIvs {
		if iv[0] <= 2 {
			t.Fatalf("post-adoption omission intervals must not reintroduce leading [1..2]: %v", postAdoptIvs)
		}
	}
	openerPlusWork := []pc11HistTurn{
		{capTokens: 1056, rows: 1, isProtectedIntent: true},
		{capTokens: 500, rows: 2},
		{capTokens: 500, rows: 2},
	}
	keptFG, _, _, _, _, droppedFG := pc11DropForegroundFitTurns(openerPlusWork, 2056, 2056, 2056, 5, 1600, 256, 8)
	if droppedFG != 1 || len(keptFG) != 2 || !keptFG[0].isProtectedIntent {
		t.Fatalf("foreground fit must preserve protected opener while dropping oldest non-protected turn: dropped=%d kept=%+v", droppedFG, keptFG)
	}
	interiorProtected := []pc11HistTurn{
		{capTokens: 600, rows: 2},                          // retired Boot 1 turn (dropped)
		{capTokens: 400, rows: 1},                          // Boot 1 checkpoint reply (dropped)
		{capTokens: 400, rows: 1, isProtectedIntent: true}, // Boot 2 user prompt (SKIPPED & preserved!)
		{capTokens: 600, rows: 2},                          // Boot 2 early exchange (dropped)
		{capTokens: 600, rows: 16},                         // Boot 2 recent tail (retained)
	}
	dropsInt, simRowsInt, _, _, _ := pc11SliceBackgroundPage(interiorProtected, 2600, 22, 100, 16, 80, 16)
	if dropsInt != 3 || simRowsInt != 17 {
		t.Fatalf("interior protected Boot 2 prompt must be skipped while allowing subsequent exchanges to reduce: drops=%d simRows=%d, want (3, 17)", dropsInt, simRowsInt)
	}

	// 3. Canonical input-boundary row accounting:
	//    - call 1 receives 1 row (opening user prompt).
	//    - restart_mid_session calls 149, 150 (tool_use+tool_result from 149),
	//      151 (checkpoint reply from 150 + Boot 2 user prompt), and 152 each receive 2 rows.
	//    - worker_fanout call 3 receives 1 assistant + 3 distinct tool results = 4 canonical rows.
	if got := pc11ScriptedStepInputRows("restart_mid_session", 1); got != 1 {
		t.Fatalf("call 1 input rows = %d, want 1", got)
	}
	for _, call := range []int{149, 150, 151, 152} {
		if got := pc11ScriptedStepInputRows("restart_mid_session", call); got != 2 {
			t.Fatalf("restart_mid_session call %d input rows = %d, want 2", call, got)
		}
	}
	if got := pc11ScriptedStepInputRows("worker_fanout", 3); got != 4 {
		t.Fatalf("worker_fanout call 3 canonical input rows = %d, want 4 (1 assistant + 3 tool results)", got)
	}
	if got := pc11ScriptedStepInputRows("worker_fanout", 2); got != 2 {
		t.Fatalf("worker_fanout call 2 canonical input rows = %d, want 2", got)
	}

	// 4. Explicit hard-ceiling reconciliation (live_budget.go:161 + NormalizeConfig 85%
	//    vs allowance_manifest.go MaxInputTokensPerSend) & Boot 2 cutoffRebuilt:
	//    1m_explicit has 0 Boot-1 cuts -> Boot 2 step 151 MUST NOT authorize a cut (I8 warm restart).
	//    131k_explicit compacts in Boot 1 -> Boot 2 step 151 authorizes the single cutoffRebuilt reset.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", err)
	if compPolicy.hardCeilingPct != 85 {
		t.Fatalf("declared hardCeilingPct = %d, want 85", compPolicy.hardCeilingPct)
	}
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	man32k, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookup 32k_auto", err)
	coordAllow32k, ok := findProducerAllowance(man32k.SendInventory, modelcall.ProducerCoordinator)
	if !ok {
		t.Fatal("missing coordinator allowance for 32k_auto")
	}
	configuredHard32k := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
	if configuredHard32k != 24576*85/100 || configuredHard32k >= coordAllow32k.MaxInputTokensPerSend {
		t.Fatalf("32k_auto hard ceiling reconciliation: configured=%d maxForeground=%d", configuredHard32k, coordAllow32k.MaxInputTokensPerSend)
	}
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-ws-fit-char4", func(s string) int { return max(1, len(s)/4) })
	profile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)

	man1m, err := lookupAllowanceManifest(manifests, "restart_mid_session", "1m_explicit")
	testutil.FailErr(t, "lookup 1m_explicit", err)
	plan1m, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session",
		host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit},
		"automatic_prefix", "gpt-5.4", cfg, man1m, profile, sched, counter)
	testutil.FailErr(t, "plan restart/1m_explicit", err)
	if plan1m.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/1m_explicit step 151 authorized cut despite 0 Boot-1 cuts")
	}

	man131k, err := lookupAllowanceManifest(manifests, "restart_mid_session", "131k_explicit")
	testutil.FailErr(t, "lookup 131k_explicit", err)
	plan131k, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session",
		host48WindowSpec{ID: "131k_explicit", WindowTokens: 131072, WindowSource: compaction.WindowSourceExplicit},
		"automatic_prefix", "gpt-5.4", cfg, man131k, profile, sched, counter)
	testutil.FailErr(t, "plan restart/131k_explicit", err)
	if !plan131k.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/131k_explicit step 151 expected cutoffRebuilt reset after Boot-1 compaction")
	}
}

// TestPC11CutStandingPreservationAndPlannerCalibration verifies:
//  1. Fail-closed full aligned standing verification on both routes: any extra
//     leading system block without independent provenance is NOT subtracted,
//     partial standing misses above standingMin are rejected on both routes,
//     and a read ending at wireStandingEnd never satisfies positive history.
//  2. Calibration (+10% margin) is actively exercised through
//     buildPC11ScriptedWorkloadPlanFromManifest with cold-start and Boot 2
//     reboot (step 151) boundaries.
func TestPC11CutStandingPreservationAndPlannerCalibration(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-cut-stand-char4", func(s string) int { return max(1, len(s)/4) })

	// 1. Standing = 15,000 + extra 128-token system block = 15,128 (aligned 15,104).
	//    Fail-closed: absent independent provenance, no subtraction occurs, so
	//    readPrefixEnd=14,976 fails against aligned 15,104 while readPrefixEnd=15,104 passes.
	standingText := strings.Repeat("S", 15000*4)
	extraSysText := strings.Repeat("E", 128*4)
	userText := strings.Repeat("U", 256*4)

	autoProfile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)
	autoBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal auto body", err)
	autoParsed, err := promptcachesim.ParseOpenAIRequest(autoBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse auto body", err)
	autoBounds := pc11ReferenceTierBounds{minStandingNeed: 7680, minHistoryNeed: 128}

	// (a) Fail-closed: extra 128-token system block is NOT subtracted, so 14,976 fails
	//     against aligned 15,104; full aligned read 15,104 passes standing.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: extra system block without provenance must fail closed (14976 < 15104)")
	}
	if !extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15104}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: expected full aligned standing hit (15104) to pass")
	}
	// (a2) Standing sequence structure + identity + exact additional history notice:
	//      Authorize excluding ONLY the single additional notice when the full
	//      prior standing sequence remains intact before it; keep wireStandingEnd
	//      for history coverage.
	baselineAutoBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal baseline auto body", err)
	baselineAutoParsed, err := promptcachesim.ParseOpenAIRequest(baselineAutoBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse baseline auto body", err)
	authStandingHashes := pc11LeadingSystemHashes(baselineAutoParsed)

	autoBoundsExactNotice := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  extraSysText,
		authorizedStandingSystemHashes: authStandingHashes,
	}
	exactHits := extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBoundsExactNotice)
	if !exactHits["standing"] || exactHits["history"] {
		t.Fatalf("automatic_prefix exact-match leading omission notice hits = %+v, want standing=true history=false", exactHits)
	}
	// Negative control 1 (wrong text): extra leading system block with non-matching text fails closed.
	autoBoundsWrongNotice := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  "different notice text",
		authorizedStandingSystemHashes: authStandingHashes,
	}
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, autoParsed, autoProfile, autoBoundsWrongNotice)["standing"] {
		t.Fatal("automatic_prefix: wrong-text extra system block must fail closed")
	}
	// Negative control 2 (notice collision): in a 2-block standing sequence
	// [standingText (15,000), lastStandingBlock (128)], replacing the last genuine
	// standing block with the exact expected notice and omitting the extra history
	// row leaves total=15,128 (aligned 15,104); read=14,976 MUST fail closed.
	lastStandingBlock := strings.Repeat("G", 128*4)
	twoBlockBaselineBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": lastStandingBlock},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal 2-block baseline body", err)
	twoBlockBaselineParsed, err := promptcachesim.ParseOpenAIRequest(twoBlockBaselineBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse 2-block baseline body", err)
	twoBlockHashes := pc11LeadingSystemHashes(twoBlockBaselineParsed)
	collisionBounds := pc11ReferenceTierBounds{
		minStandingNeed:                7680,
		minHistoryNeed:                 128,
		expectedLeadingOmissionNotice:  extraSysText,
		authorizedStandingSystemHashes: twoBlockHashes,
	}
	collisionBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": standingText},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal collision body", err)
	collisionParsed, err := promptcachesim.ParseOpenAIRequest(collisionBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse collision body", err)
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, collisionParsed, autoProfile, collisionBounds)["standing"] {
		t.Fatal("automatic_prefix: notice-collision replacing last genuine standing block must fail closed")
	}
	// Negative control 3 (changed standing): mutating the genuine standing block even
	// when the exact expected additional history notice is present MUST fail closed.
	changedStandingBody, err := json.Marshal(map[string]any{
		"model": "gpt-5.4",
		"messages": []map[string]any{
			{"role": "system", "content": strings.Repeat("M", 15000*4)},
			{"role": "system", "content": extraSysText},
			{"role": "user", "content": userText},
		},
	})
	testutil.FailErr(t, "marshal changed standing body", err)
	changedStandingParsed, err := promptcachesim.ParseOpenAIRequest(changedStandingBody, nil, autoProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse changed standing body", err)
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 14976}}, changedStandingParsed, autoProfile, autoBoundsExactNotice)["standing"] {
		t.Fatal("automatic_prefix: genuinely changed standing block with valid notice must fail closed")
	}
	// (a3) attempt_control.go attemptResumeRows (32) suppression boundary:
	if pc11AttemptAdmitted(100, 116) || pc11AttemptAdmitted(100, 131) {
		t.Fatal("background compaction must remain suppressed while appended rows < 32")
	}
	if !pc11AttemptAdmitted(100, 132) || !pc11AttemptAdmitted(0, 10) {
		t.Fatal("background compaction must unlock at >= 32 appended rows or after generation/intent reset")
	}
	// (b) Read ending at wireStandingEnd (15,128) MUST NOT satisfy positive history requirement.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15128}}, autoParsed, autoProfile, autoBounds)["history"] {
		t.Fatal("automatic_prefix: read ending at wireStandingEnd (15128) must NOT satisfy positive history requirement")
	}
	// (c) Partial standing miss above standingMin (10,240 >= 7,680, < 15,104) MUST FAIL.
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 10240}}, autoParsed, autoProfile, autoBounds)["standing"] {
		t.Fatal("automatic_prefix: partial standing miss (10240 < 15104) above standingMin (7680) must be rejected")
	}

	// (d) direct_claude: full standing hit passes; partial standing miss above standingMin fails.
	directProfile := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", sched)
	directBody, err := json.Marshal(map[string]any{
		"model":  "claude-sonnet-4-6",
		"system": []map[string]any{{"type": "text", "text": standingText, "cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}},
		"messages": []map[string]any{
			{"role": "user", "content": []map[string]any{{"type": "text", "text": userText}}},
		},
	})
	testutil.FailErr(t, "marshal direct body", err)
	directParsed, err := promptcachesim.ParseAnthropicRequest(directBody, directProfile, counter, promptcachesim.ParseOptions{})
	testutil.FailErr(t, "parse direct body", err)
	directBounds := pc11ReferenceTierBounds{minStandingNeed: 7680, minHistoryNeed: 0}
	if !extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 15000}}, directParsed, directProfile, directBounds)["standing"] {
		t.Fatal("direct_claude: expected full standing hit (15000) to pass")
	}
	if extractPC11TierHits([]promptcachesim.IntervalRecord{{Bin: "read", StartTokens: 0, EndTokens: 10240}}, directParsed, directProfile, directBounds)["standing"] {
		t.Fatal("direct_claude: partial standing miss (10240 < 15000) above standingMin (7680) must be rejected")
	}

	// 2. Exercise calibration choice through buildPC11ScriptedWorkloadPlanFromManifest:
	//    (a) implementation_long/32k_auto calibrated warm turns trigger strictly
	//        before uncalibrated raw-input fit, while Boot 1 step 1 has no cut.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	man32k, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookup implementation_long/32k_auto", err)
	win32k := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
	plan, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "automatic_prefix", "gpt-5.4", cfg, man32k, autoProfile, sched, counter)
	testutil.FailErr(t, "plan implementation_long/32k_auto", err)
	if plan.steps[1].authorizedCut {
		t.Fatal("Boot 1 step 1 must not authorize a cut on cold start")
	}
	compPolicy, err := pc11LoadDeclaredCompactionPolicy(cfg)
	testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", err)
	hardCeiling := min(man32k.Window.EffectiveLiveBudgetTokens*compPolicy.hardCeilingPct/100, plan.inputs.MaxForegroundInputTokens)
	fitFrame := plan.inputs.ScriptedStandingDriverTokens + plan.inputs.ScriptedVolatileTailTokens
	accHist := 0
	uncalibratedFirst := 0
	for _, ps := range plan.steps {
		if ps.producer != modelcall.ProducerCoordinator {
			continue
		}
		stepBind := ps.newHistoryFitBindingTokens
		if stepBind <= 0 {
			stepBind = ps.newHistoryCapTokens
		}
		if trig, _ := pc11ForegroundFitTrigger(false, fitFrame, accHist, stepBind, hardCeiling, plan.inputs.PhysicalResidualTokens); trig {
			uncalibratedFirst = ps.occurrenceIndex
			break
		}
		accHist += stepBind
	}
	if plan.firstAuthorizedCutStep <= 2 || (uncalibratedFirst > 0 && plan.firstAuthorizedCutStep >= uncalibratedFirst) {
		t.Fatalf("expected calibrated planner first cut (%d) strictly before uncalibrated raw-input fit (%d)",
			plan.firstAuthorizedCutStep, uncalibratedFirst)
	}
	//    (b) restart_mid_session Boot 2 step 151 reboot calibration boundary through
	//        the planner: on 1m_auto (0 Boot-1 cuts, uncalibrated Boot 2 step 151),
	//        step 151 MUST NOT authorize a cut.
	manRestart1mAuto, err := lookupAllowanceManifest(manifests, "restart_mid_session", "1m_auto")
	testutil.FailErr(t, "lookup restart_mid_session/1m_auto", err)
	win1mAuto := host48WindowSpec{ID: "1m_auto", WindowTokens: 1048576, WindowSource: compaction.WindowSourceAuto}
	planRestart, err := buildPC11ScriptedWorkloadPlanFromManifest("restart_mid_session", win1mAuto, "automatic_prefix", "gpt-5.4", cfg, manRestart1mAuto, autoProfile, sched, counter)
	testutil.FailErr(t, "plan restart_mid_session/1m_auto", err)
	if planRestart.steps[151].authorizedCut {
		t.Fatal("restart_mid_session/1m_auto Boot 2 step 151 must not authorize a cut (0 Boot-1 cuts, post-reboot uncalibrated)")
	}
}

// TestPC11RecallIndexScriptedMatches verifies that recall index construction
// gates both opener and Boot 2 user prompts on scripted query matches, enforces
// exact fixture role ordering and monotonic Ord/Seq coordinates, omits
// nonmatching openers (preventing phantom write allowance), and selects the
// tool record for step-2 record lookup.
func TestPC11RecallIndexScriptedMatches(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	counter := promptcachesim.NewFixtureCounter("pc11-recall-match-char4", func(s string) int { return max(1, len(s)/4) })
	const (
		userID = "00000000-0000-4000-8000-000000000201"
		toolID = "00000000-0000-4000-8000-000000000202"
		asstID = "00000000-0000-4000-8000-000000000203"
	)
	handles := []string{"read#1", "command#1"}

	// restart_mid_session: opener does NOT contain H48RestartAnchor001; Boot 2 user
	// prompt DOES. Exact 3 entries must be [tool, user, assistant] with monotonic Ord/Seq.
	restartOpener := host48FirstPrompt("restart_mid_session")
	if strings.Contains(restartOpener, "H48RestartAnchor001") {
		t.Fatalf("expected restart_mid_session opener not to contain H48RestartAnchor001: %q", restartOpener)
	}
	_, restartRaw, err := pc11ProjectCommandResultBlocks("call_h48_001", "package h48rb\nfunc H48RestartAnchor001() string { return \"rb-001\" }\n")
	testutil.FailErr(t, "project restart mod001", err)
	restartIdxTok, _, restartIdxRes, err := pc11MeasureRecallIndexTurn(
		"restart_mid_session", "H48RestartAnchor001", restartOpener, restartRaw, userID, toolID, asstID, handles, 1800, counter,
	)
	testutil.FailErr(t, "pc11MeasureRecallIndexTurn restart_mid_session", err)
	if restartIdxRes.History == nil || len(restartIdxRes.History.Entries) != 3 {
		t.Fatalf("restart_mid_session recall index entries = %+v, want 3", restartIdxRes.History)
	}
	wantRestartRoles := []string{"tool", "user", "assistant"}
	for i, wantRole := range wantRestartRoles {
		if got := restartIdxRes.History.Entries[i].Role; got != wantRole {
			t.Fatalf("restart_mid_session entry %d role = %q, want %q", i, got, wantRole)
		}
	}
	if restartIdxRes.History.Entries[0].MessageID != toolID {
		t.Fatalf("restart_mid_session first match MessageID = %q, want tool %q", restartIdxRes.History.Entries[0].MessageID, toolID)
	}
	// Step 2 record lookup must still select the tool entry and pass structural verification.
	_, _, err = pc11MeasureRecallRecordTurn(restartIdxRes, restartRaw, 1800, counter)
	testutil.FailErr(t, "pc11MeasureRecallRecordTurn restart_mid_session", err)

	// review_short: opener DOES contain H48Anchor001 -> exact [user, tool, assistant].
	reviewOpener := host48FirstPrompt("review_short")
	_, reviewRaw, err := pc11ProjectCommandResultBlocks("call_h48_001", "package h48pkg\nfunc H48Anchor001() string { return \"v-001\" }\n")
	testutil.FailErr(t, "project review mod001", err)
	_, _, reviewIdxRes, err := pc11MeasureRecallIndexTurn(
		"review_short", "H48Anchor001", reviewOpener, reviewRaw, userID, toolID, asstID, handles, 1800, counter,
	)
	testutil.FailErr(t, "pc11MeasureRecallIndexTurn review_short", err)
	wantReviewRoles := []string{"user", "tool", "assistant"}
	for i, wantRole := range wantReviewRoles {
		if got := reviewIdxRes.History.Entries[i].Role; got != wantRole {
			t.Fatalf("review_short entry %d role = %q, want %q", i, got, wantRole)
		}
	}

	// Nonmatching opener on review_short must fail fixture verification (never silently
	// drop a required match or grant phantom write allowance).
	if _, _, _, err := pc11MeasureRecallIndexTurn(
		"review_short", "H48Anchor001", "unrelated opener without anchor", reviewRaw, userID, toolID, asstID, handles, 1800, counter,
	); err == nil {
		t.Fatal("expected error when review_short opener omits anchorQuery")
	}
	// Extra phantom opener match on restart_mid_session must also fail fixture verification.
	if tok, _, _, err := pc11MeasureRecallIndexTurn(
		"restart_mid_session", "H48RestartAnchor001", "phantom opener H48RestartAnchor001", restartRaw, userID, toolID, asstID, handles, 1800, counter,
	); err == nil {
		t.Fatalf("expected error when restart_mid_session opener grants phantom 4th entry (tok=%d vs %d)", tok, restartIdxTok)
	}
}

func TestPC11CommandProjectionAndReceiptEligibility(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	catalog, err := toolschema.LoadBundled()
	testutil.FailErr(t, "LoadBundled", err)
	counter := promptcachesim.NewFixtureCounter("pc11-cmd-proj", func(s string) int {
		return max(1, len(s)/4)
	})

	// 1. Ask vs Build command schema projection (toolexecution.ProjectCommandMeta
	//    + PruneCommandParkSchema): Build includes mutation/external_exec/network
	//    description_effects and progress_update, so Build > Ask strictly.
	askWire, askFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"command"}, true)
	testutil.FailErr(t, "project ask command", err)
	buildWire, buildFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"command", "update_progress"}, false)
	testutil.FailErr(t, "project build command", err)
	// Compare command alone in build mode by subtracting update_progress.
	progWire, progFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"update_progress"}, false)
	testutil.FailErr(t, "project update_progress", err)
	buildCmdWire, buildCmdFit := buildWire-progWire, buildFit-progFit
	if buildCmdWire <= askWire || buildCmdFit <= askFit {
		t.Fatalf("expected build command projection (%d/%d) > ask (%d/%d)", buildCmdWire, buildCmdFit, askWire, askFit)
	}
	// 1b. Tool-identity verification: bundled skills are
	//     discovered so skills_read stays offered on observe_investigate and
	//     implement_investigate, while implement_park omits it by surface floor.
	askList, buildList, parkList, _, err := pc11LoadActiveToolLists()
	testutil.FailErr(t, "pc11LoadActiveToolLists", err)
	if !slices.Contains(askList, "skills_read") || !slices.Contains(buildList, "skills_read") {
		t.Fatalf("expected skills_read in observe_investigate and implement_investigate floors")
	}
	if slices.Contains(parkList, "skills_read") {
		t.Fatalf("expected implement_park floor to omit skills_read")
	}
	skillsWire, skillsFit, _, err := pc11CountProjectedToolSchemas(catalog, counter, []string{"skills_read"}, false)
	testutil.FailErr(t, "project skills_read", err)
	if skillsWire <= 0 || skillsFit <= 0 {
		t.Fatalf("expected skills_read to be counted (not hidden), got wire=%d fit=%d", skillsWire, skillsFit)
	}
	// Verify tools.ProjectProviderToolMeta compacts update_progress.objective.
	progMeta, ok := catalog.ToolMeta("update_progress")
	if !ok {
		t.Fatal("bundled catalog missing update_progress")
	}
	rawProgArgs, err := json.Marshal(toolschema.ProjectToolArgsSchema("update_progress", progMeta.ArgsSchema, toolschema.ProjectOptions{}))
	testutil.FailErr(t, "marshal raw update_progress args", err)
	if progFit >= tokenest.EstimateDefault(progMeta.Name)+tokenest.EstimateDefault(progMeta.Description)+16+tokenest.EstimateDefault(string(rawProgArgs)) {
		t.Fatalf("expected ProjectProviderToolMeta to compact update_progress.objective, got progFit=%d", progFit)
	}

	// 1c. Bundled stock skills & implement-spawn projection:
	//     ResolveStockCatalog isolates bundled skills from local device extension
	//     state, filters per-surface via SkillToolsOfferedForReader, and returns
	//     a deterministic sorted list; RenderImplementSpawnInject renders the real
	//     spawn guidance when task is offered.
	askPlan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "observe_investigate", SessionMode: api.SessionModeAsk}, 1)
	testutil.FailErr(t, "CompileToolPlan observe_investigate Ask", err)
	if askPlan.Addressable("update_progress") || askPlan.Addressable("ask_user") {
		t.Fatalf("observe_investigate in Ask mode without active workflow must omit update_progress and ask_user")
	}
	// Verify shared pc11ProjectToolMetas prunes read-only command fields in Ask mode
	// (fail-closed if command/properties is absent) and applies profile-specific
	// watch projection (coordinator retains standing; explore_readonly worker
	// restricts delivery to ["collect"] and removes standing).
	toolProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	askMetas, askProjected, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, askList, true)
	testutil.FailErr(t, "pc11ProjectToolMetas ask", err)
	if _, hasProg := askProjected[progress.AuthoringToolID]; hasProg {
		t.Fatalf("Ask-projected schemas without active workflow must omit %q", progress.AuthoringToolID)
	}
	if _, hasAskUser := askProjected["ask_user"]; hasAskUser {
		t.Fatalf("Ask-projected schemas without active workflow must omit ask_user")
	}
	gotAskNames := make([]string, 0, len(askMetas))
	for _, m := range askMetas {
		gotAskNames = append(gotAskNames, m.Name)
	}
	wantAskNames := slices.Clone(askPlan.ImmediateNames())
	sort.Strings(gotAskNames)
	sort.Strings(wantAskNames)
	if !slices.Equal(gotAskNames, wantAskNames) {
		t.Fatalf("Ask-projected observe_investigate tool names = %v, want compiled plan %v", gotAskNames, wantAskNames)
	}
	cmdSchema, hasCmd := askProjected["command"]
	if !hasCmd {
		t.Fatalf("Ask-projected schemas missing command")
	}
	cmdProps, ok := cmdSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Ask-projected command schema missing properties map: %#v", cmdSchema)
	}
	for _, pruned := range toolschema.CommandReadOnlyPrunedFields() {
		if _, stillPresent := cmdProps[pruned]; stillPresent {
			t.Fatalf("Ask-projected command schema must prune %q", pruned)
		}
	}
	coordWatch, hasCoordWatch := askProjected["watch"]
	if !hasCoordWatch {
		t.Fatalf("Ask-projected coordinator schemas must retain watch")
	}
	coordWatchProps, ok := coordWatch["properties"].(map[string]any)
	if !ok {
		t.Fatalf("coordinator watch schema missing properties map")
	}
	if _, hasStanding := coordWatchProps["standing"]; !hasStanding {
		t.Fatalf("coordinator watch schema should retain standing property")
	}
	// Schema-isolation control: projecting a non-coordinator profile before the
	// coordinator profile must never mutate the shared stock catalog or affect
	// subsequent coordinator projections (watch and watch_control).
	stockWatchCtrlBefore, ok := catalog.ToolMeta("watch_control")
	if !ok {
		t.Fatalf("bundled catalog missing watch_control")
	}
	stockWatchCtrlBeforeJSON, err := json.Marshal(stockWatchCtrlBefore.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch_control before", err)
	stockWatchBefore, ok := catalog.ToolMeta("watch")
	if !ok {
		t.Fatalf("bundled catalog missing watch")
	}
	stockWatchBeforeJSON, err := json.Marshal(stockWatchBefore.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch before", err)
	_, workerProjected, err := pc11ProjectToolMetas(catalog, toolProfiles, "explore_readonly", []string{"command", "watch", "watch_control"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas explore_readonly command+watch+watch_control", err)
	workerCmdProps, ok := workerProjected["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("explore_readonly command schema missing properties map")
	}
	for _, pruned := range toolschema.CommandReadOnlyPrunedFields() {
		if _, stillPresent := workerCmdProps[pruned]; stillPresent {
			t.Fatalf("explore_readonly command schema must prune %q (profile command_effects=[read_only])", pruned)
		}
	}
	workerWatchProps, ok := workerProjected["watch"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch schema missing properties map")
	}
	if _, hasStanding := workerWatchProps["standing"]; hasStanding {
		t.Fatalf("non-coordinator watch schema must omit standing property")
	}
	deliveryProp, ok := workerWatchProps["delivery"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch schema missing delivery property")
	}
	deliveryEnum, ok := deliveryProp["enum"].([]any)
	if !ok || len(deliveryEnum) != 1 || deliveryEnum[0] != "collect" {
		t.Fatalf("non-coordinator watch delivery enum = %#v, want [collect]", deliveryProp["enum"])
	}
	workerWatchCtrlProps, ok := workerProjected["watch_control"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch_control schema missing properties map")
	}
	wcDelivery, ok := workerWatchCtrlProps["delivery"].(map[string]any)
	if !ok {
		t.Fatalf("worker watch_control schema missing delivery property")
	}
	wcDeliveryEnum, ok := wcDelivery["enum"].([]any)
	if !ok || len(wcDeliveryEnum) != 1 || wcDeliveryEnum[0] != "collect" {
		t.Fatalf("non-coordinator watch_control delivery enum = %#v, want [collect]", wcDelivery["enum"])
	}
	// Verify stock catalog and subsequent coordinator watch_control projection were not mutated.
	stockWatchCtrlAfter, _ := catalog.ToolMeta("watch_control")
	stockWatchCtrlAfterJSON, err := json.Marshal(stockWatchCtrlAfter.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch_control after", err)
	if string(stockWatchCtrlAfterJSON) != string(stockWatchCtrlBeforeJSON) {
		t.Fatalf("projecting explore_readonly mutated stock watch_control schema")
	}
	stockWatchAfter, _ := catalog.ToolMeta("watch")
	stockWatchAfterJSON, err := json.Marshal(stockWatchAfter.ArgsSchema)
	testutil.FailErr(t, "marshal stock watch after", err)
	if string(stockWatchAfterJSON) != string(stockWatchBeforeJSON) {
		t.Fatalf("projecting explore_readonly mutated stock watch schema")
	}
	_, coordAfterWorker, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, []string{"watch", "watch_control"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas coordinator after worker", err)
	if coordWCProps, ok := coordAfterWorker["watch_control"]["properties"].(map[string]any); ok {
		if dProp, ok := coordWCProps["delivery"].(map[string]any); ok {
			if enumVals, ok := dProp["enum"].([]any); ok && len(enumVals) <= 1 {
				t.Fatalf("coordinator watch_control delivery enum unexpectedly narrowed to %#v after worker projection", enumVals)
			}
		}
	}
	if _, _, err := pc11ProjectToolMetas(catalog, toolProfiles, "nonexistent_pc11_profile", []string{"command"}, false); err == nil {
		t.Fatalf("pc11ProjectToolMetas must fail closed on unknown profile ID")
	}
	// Ask-mode ConstrainSessionProfiles control: observe_investigate must define
	// and constrain profile_command_mutation/external_exec to false while
	// implement_investigate retains them as true.
	askRdr, err := pc11CompileSurfaceToolPlan("observe_investigate")
	testutil.FailErr(t, "pc11CompileSurfaceToolPlan observe_investigate", err)
	buildRdr, err := pc11CompileSurfaceToolPlan("implement_investigate")
	testutil.FailErr(t, "pc11CompileSurfaceToolPlan implement_investigate", err)
	askVars, err := prompts.Vars(askRdr, nil)
	testutil.FailErr(t, "prompts.Vars observe_investigate", err)
	buildVars, err := prompts.Vars(buildRdr, nil)
	testutil.FailErr(t, "prompts.Vars implement_investigate", err)
	requireBoolVar := func(vars map[string]any, label, key string, want bool) {
		raw, exists := vars[key]
		if !exists {
			t.Fatalf("%s missing required reader fact %q", label, key)
		}
		got, ok := raw.(bool)
		if !ok {
			t.Fatalf("%s reader fact %q has non-bool type %T (%v)", label, key, raw, raw)
		}
		if got != want {
			t.Fatalf("%s reader fact %q = %v, want %v", label, key, got, want)
		}
	}
	requireBoolVar(askVars, "observe_investigate", "profile_command_mutation", false)
	requireBoolVar(askVars, "observe_investigate", "profile_command_external_exec", false)
	requireBoolVar(buildVars, "implement_investigate", "profile_command_mutation", true)
	requireBoolVar(buildVars, "implement_investigate", "profile_command_external_exec", true)
	// ProfileCanPark control (executor_tool_metadata.go:160-166, toolschema/projection.go:337-342):
	// PruneCommandParkSchema deletes until_complete. Both coordinator (where wait
	// is deferred on implement_investigate) and explore_readonly declare wait: sticky
	// and process_done, so both retain until_complete; a profile lacking process_done
	// or wait visibility prunes until_complete.
	_, buildCoordProj, err := pc11ProjectToolMetas(catalog, toolProfiles, prompts.CoordinatorProfileID, buildList, false)
	testutil.FailErr(t, "pc11ProjectToolMetas coordinator build", err)
	buildCmdProps, ok := buildCoordProj["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("coordinator build command schema missing properties map")
	}
	if _, hasUntilComplete := buildCmdProps["until_complete"]; !hasUntilComplete {
		t.Fatalf("coordinator build command schema must retain until_complete (wait + process_done visible in coordinator profile)")
	}
	if _, hasUntilComplete := workerCmdProps["until_complete"]; !hasUntilComplete {
		t.Fatalf("explore_readonly command schema must retain until_complete (wait + process_done visible in explore_readonly profile)")
	}
	noParkProfiles := slices.Clone(toolProfiles)
	for i := range noParkProfiles {
		if noParkProfiles[i].ID == "explore_readonly" {
			noParkProfiles[i].WaitConditions = nil
		}
	}
	_, noParkProj, err := pc11ProjectToolMetas(catalog, noParkProfiles, "explore_readonly", []string{"command"}, false)
	testutil.FailErr(t, "pc11ProjectToolMetas no-park profile", err)
	noParkCmdProps, ok := noParkProj["command"]["properties"].(map[string]any)
	if !ok {
		t.Fatalf("no-park command schema missing properties map")
	}
	if _, hasUntilComplete := noParkCmdProps["until_complete"]; hasUntilComplete {
		t.Fatalf("profile without process_done wait_conditions must prune until_complete")
	}
	// RunStateRunning overlay control (surface/profile.go:73-75,262-265):
	// binding the running workflow overlay increases standing prompt tokens.
	implNoOverlay, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt without running overlay", err)
	implWithOverlay, err := pc11RenderCoordinatorStandingPrompt(
		counter, "implement_investigate", "agents/coordinator-surface-investigate.md",
		[]string{"agents/coordinator-mode-implement-investigate.md", "agents/coordinator-mode-running.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt with running overlay", err)
	if implWithOverlay <= implNoOverlay {
		t.Fatalf("expected RunStateRunning overlay to add standing prompt tokens: with=%d without=%d", implWithOverlay, implNoOverlay)
	}
	// Ambient host-resources + inventory-sensitivity + PATH-invariance control
	// (machine.go:117-123, ambient.go:149-164): Build (mutationCapable=true)
	// projects ambient host resources and changes when inventory changes, while
	// Ask (mutationCapable=false) omits them for PromptOmit+AccessAllow states.
	buildHostRes, err := pc11ProjectAmbientHostResources(buildRdr, true)
	testutil.FailErr(t, "pc11ProjectAmbientHostResources build", err)
	buildHostResSmall, err := pc11ProjectAmbientHostResourcesForInventory(buildRdr, true, []string{"go"})
	testutil.FailErr(t, "pc11ProjectAmbientHostResourcesForInventory go-only", err)
	askHostRes, err := pc11ProjectAmbientHostResources(askRdr, false)
	testutil.FailErr(t, "pc11ProjectAmbientHostResources ask", err)
	if len(buildHostRes.HostResources) == 0 {
		t.Fatalf("expected non-empty ambient host resources for Build (mutationCapable=true)")
	}
	if len(buildHostResSmall.HostResources) >= len(buildHostRes.HostResources) {
		t.Fatalf("expected smaller host-resource inventory to project fewer ambient rows: small=%d full=%d",
			len(buildHostResSmall.HostResources), len(buildHostRes.HostResources))
	}
	if len(askHostRes.HostResources) != 0 {
		t.Fatalf("expected empty ambient host resources for Ask (mutationCapable=false), got %d", len(askHostRes.HostResources))
	}
	// hostresources/discovery.go:102: realizations with empty Platforms apply on
	// every platform, so gh-cli retains its declared capability uses.
	ghHostRes, err := pc11ProjectAmbientHostResourcesForInventory(buildRdr, true, []string{"gh-cli"})
	testutil.FailErr(t, "pc11ProjectAmbientHostResourcesForInventory gh-cli", err)
	if len(ghHostRes.HostResources) != 1 || len(ghHostRes.HostResources[0].Uses) == 0 {
		t.Fatalf("expected gh-cli platform-agnostic realization to project uses, got %+v", ghHostRes.HostResources)
	}
	if usesVar := prompts.AgentPromptSurfaceTemplateVars(ghHostRes)["agent_host_resource_uses"]; usesVar == nil {
		t.Fatal("expected non-nil agent_host_resource_uses for gh-cli")
	}
	askPromptDiag, err := pc11RenderCoordinatorStandingPrompt(
		counter, "observe_investigate", "agents/coordinator-surface-ask.md",
		[]string{"agents/coordinator-mode-observe-investigate.md"},
	)
	testutil.FailErr(t, "pc11RenderCoordinatorStandingPrompt observe_investigate", err)
	askToolDiag, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, askList, true)
	testutil.FailErr(t, "pc11CountProjectedToolSchemas ask", err)
	buildToolDiag, _, _, err := pc11CountProjectedToolSchemas(catalog, counter, buildList, false)
	testutil.FailErr(t, "pc11CountProjectedToolSchemas build", err)
	t.Logf("PC11 standing breakdown (counter=%s): observe_investigate prompt=%d tools=%d total=%d | implement_investigate prompt=%d tools=%d total=%d",
		counter.Identity, askPromptDiag, askToolDiag, askPromptDiag+askToolDiag, implWithOverlay, buildToolDiag, implWithOverlay+buildToolDiag)
	// Digit-width read-handle selector control: distinct sentinel sizes verify
	// exact 9/10 and 99/100 boundaries (and post-restart step 152 -> seq 150)
	// for cap, canonical binding, and projected fit binding.
	rbModSizes, err := pc11MeasureModReadTurns("restart_mid_session", "32k_auto", 4096, counter)
	testutil.FailErr(t, "pc11MeasureModReadTurns restart_mid_session", err)
	t.Logf("PC11 restart_mid_session read sizes: 1d(cap=%d bind=%d fit=%d) 2d(cap=%d bind=%d fit=%d) 3d(cap=%d bind=%d fit=%d)",
		rbModSizes.turnCap, rbModSizes.turnBinding, rbModSizes.turnFitBinding,
		rbModSizes.turnCap2, rbModSizes.turnBinding2, rbModSizes.turnFitBinding2,
		rbModSizes.turnCap3, rbModSizes.turnBinding3, rbModSizes.turnFitBinding3)
	sentinelOcc := pc11ScriptedOccurrenceSizes{
		catModTurnCap:         101,
		catModTurnCap2:        202,
		catModTurnCap3:        303,
		catModTurnBinding:     111,
		catModTurnBinding2:    222,
		catModTurnBinding3:    333,
		catModTurnFitBinding:  121,
		catModTurnFitBinding2: 232,
		catModTurnFitBinding3: 343,
	}
	for _, tc := range []struct {
		step     int
		wantCap  int
		wantBind int
		wantFit  int
	}{
		{step: 10, wantCap: 101, wantBind: 111, wantFit: 121},  // cmdSeq=9 (1-digit)
		{step: 11, wantCap: 202, wantBind: 222, wantFit: 232},  // cmdSeq=10 (2-digit)
		{step: 100, wantCap: 202, wantBind: 222, wantFit: 232}, // cmdSeq=99 (2-digit)
		{step: 101, wantCap: 303, wantBind: 333, wantFit: 343}, // cmdSeq=100 (3-digit)
		{step: 152, wantCap: 303, wantBind: 333, wantFit: 343}, // post-restart cmdSeq=150 (3-digit)
	} {
		gotCap, _ := pc11ScriptedCoordinatorTurnTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		gotBind := pc11ScriptedCoordinatorTurnBindingTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		gotFit := pc11ScriptedCoordinatorTurnFitBindingTokens("restart_mid_session", tc.step, 300, sentinelOcc)
		if gotCap != tc.wantCap || gotBind != tc.wantBind || gotFit != tc.wantFit {
			t.Fatalf("restart_mid_session step=%d got (cap=%d bind=%d fit=%d), want (%d %d %d)",
				tc.step, gotCap, gotBind, gotFit, tc.wantCap, tc.wantBind, tc.wantFit)
		}
	}
	for _, surfaceID := range []string{"observe_investigate", "implement_investigate"} {
		rdr, rErr := pc11CompileSurfaceToolPlan(surfaceID)
		testutil.FailErr(t, "pc11CompileSurfaceToolPlan "+surfaceID, rErr)
		skItems, sErr := pc11LoadStockSkillsForReader(rdr)
		testutil.FailErr(t, "pc11LoadStockSkillsForReader "+surfaceID, sErr)
		if len(skItems) == 0 {
			t.Fatalf("expected non-empty bundled stock skills for %s", surfaceID)
		}
		for i := 1; i < len(skItems); i++ {
			prev, _ := skItems[i-1]["name"].(string)
			cur, _ := skItems[i]["name"].(string)
			if prev > cur {
				t.Fatalf("stock skills for %s not sorted: %q > %q", surfaceID, prev, cur)
			}
		}
	}
	askBoard, err := pc11RenderBoardOrientationInject("review_short", "observe_investigate", false, askList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject ask", err)
	buildBoard, err := pc11RenderBoardOrientationInject("implementation_long", "implement_investigate", false, buildList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject build", err)
	_, _, _, workerList, err := pc11LoadActiveToolLists()
	testutil.FailErr(t, "pc11LoadActiveToolLists worker", err)
	workerBoard, err := pc11RenderBoardOrientationInject("worker_fanout", "", true, workerList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject worker", err)
	if len(askBoard) == 0 || len(buildBoard) == 0 || len(workerBoard) == 0 {
		t.Fatalf("expected non-empty rendered board orientations: ask=%d build=%d worker=%d", len(askBoard), len(buildBoard), len(workerBoard))
	}
	workerRoundTok, err := pc11CountWorkerRoundInject(counter)
	testutil.FailErr(t, "pc11CountWorkerRoundInject", err)
	if workerRoundTok <= 0 {
		t.Fatalf("expected positive worker-round volatile tail tokens, got %d", workerRoundTok)
	}
	if len(buildBoard) <= len(askBoard) {
		t.Fatalf("expected build board orientation (%d chars) > ask (%d chars)", len(buildBoard), len(askBoard))
	}
	// Replay-host independence control: altering PATH on the
	// evaluating machine must not change the rendered offline board orientation.
	t.Setenv("PATH", "/nonexistent-pc11-path-control")
	askBoardAltEnv, err := pc11RenderBoardOrientationInject("review_short", "observe_investigate", false, askList)
	testutil.FailErr(t, "pc11RenderBoardOrientationInject ask alt PATH", err)
	if askBoardAltEnv != askBoard {
		t.Fatalf("board orientation must be invariant to replay-host PATH: len %d vs %d", len(askBoardAltEnv), len(askBoard))
	}
	wfBlock, err := pc11RenderActiveWorkflowInject("implementation_long", "implement_investigate", buildList)
	testutil.FailErr(t, "pc11RenderActiveWorkflowInject", err)
	pendingTS, err := pc11RenderProgressTurnState(progress.ProgressStatePending)
	testutil.FailErr(t, "pc11RenderProgressTurnState pending", err)
	doneTS, err := pc11RenderProgressTurnState(progress.ProgressStateDone)
	testutil.FailErr(t, "pc11RenderProgressTurnState done", err)
	if pendingTS == doneTS {
		t.Fatal("expected pending and done progress turn-state projections to differ")
	}
	// Behavioral comparison against a full standing-plus-state transcript.ProjectFor
	// projection: verify the turn-state row carries host-data projection without
	// duplicating the standing authority notice (no literal wording assertions).
	standingStub := api.Message{
		ID:        "00000000-0000-4000-8000-000000000090",
		Role:      api.MessageRoleSystem,
		Content:   "standing",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
	}
	stateStub := api.Message{
		ID:        "00000000-0000-4000-8000-000000000091",
		Role:      api.MessageRoleSystem,
		Content:   "state-body",
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierTrusted,
	}
	fullProj := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{standingStub, stateStub})
	if len(fullProj) != 2 {
		t.Fatalf("expected 2 projected rows for standing+state, got %d", len(fullProj))
	}
	stateWrapperPrefix := strings.TrimSuffix(fullProj[1].Content, "state-body")
	if stateWrapperPrefix == "" {
		t.Fatal("expected non-empty host-data projection prefix from transcript.ProjectFor")
	}
	authNotice := transcript.ContentAuthorityNotice(transcript.AudiencePublisher)
	for label, ts := range map[string]string{"pending": pendingTS, "done": doneTS} {
		if !strings.HasPrefix(ts, stateWrapperPrefix) {
			t.Fatalf("progress turn state (%s) did not match full standing+state ProjectFor framing", label)
		}
		if strings.Contains(ts, authNotice) {
			t.Fatalf("progress turn state (%s) must not duplicate standing authority notice", label)
		}
	}
	// Compaction replacement projection control (request_fit.go:78 vs registry.go:451):
	// fitBindingTok measures unprojected ApplyView output, whereas wireTok measures
	// registry.go:451 transcript.Project output (strictly larger under identical host estimator).
	_, _, repFitEst, repWireEst, err := pc11RenderScriptedCompactionReplacement(
		24576, nil, []pc11HistTurn{{startOrd: 4, rows: 2, readIdx: 1, modIdx: 1, bindingTokens: 226}}, pc11HostEstimateCounter(),
	)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement projection control", err)
	if repWireEst <= repFitEst {
		t.Fatalf("expected registry.go:451 wire projection (%d) > unprojected ApplyView fit (%d)", repWireEst, repFitEst)
	}
	// Empty-stdout command receipt control (program_output_delivery.go:133-144):
	// commands that produce no stdout (e.g. file-redirect write) do not stage a
	// stdout stream and must omit stdout_ref and outputs, whereas non-empty stdout
	// includes both.
	_, emptyOutRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_empty_out", "", "", 10, 1)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksWithEffects empty stdout", err)
	_, nonEmptyOutRaw, err := pc11ProjectCommandResultBlocksWithEffects("call_nonempty_out", "pkg/mod001.go", "package h48pkg\n", 10, 0)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksWithEffects non-empty stdout", err)
	emptyJSONStart := strings.Index(emptyOutRaw, "{")
	nonEmptyJSONStart := strings.Index(nonEmptyOutRaw, "{")
	if emptyJSONStart < 0 || nonEmptyJSONStart < 0 {
		t.Fatalf("expected JSON payload in command receipts")
	}
	var emptyPayload, nonEmptyPayload map[string]any
	testutil.FailErr(t, "unmarshal empty-stdout receipt", json.Unmarshal([]byte(emptyOutRaw[emptyJSONStart:]), &emptyPayload))
	testutil.FailErr(t, "unmarshal non-empty-stdout receipt", json.Unmarshal([]byte(nonEmptyOutRaw[nonEmptyJSONStart:]), &nonEmptyPayload))
	if _, hasRef := emptyPayload["stdout_ref"]; hasRef {
		t.Fatalf("empty-stdout command receipt must omit stdout_ref, got %v", emptyPayload["stdout_ref"])
	}
	if _, hasOutputs := emptyPayload["outputs"]; hasOutputs {
		t.Fatalf("empty-stdout command receipt must omit outputs, got %v", emptyPayload["outputs"])
	}
	if _, hasRef := nonEmptyPayload["stdout_ref"]; !hasRef {
		t.Fatalf("non-empty-stdout command receipt must include stdout_ref")
	}
	if _, hasOutputs := nonEmptyPayload["outputs"]; !hasOutputs {
		t.Fatalf("non-empty-stdout command receipt must include outputs")
	}
	// Tool-call argument serialization control (anthropic_wire.go, openai.go,
	// compaction/tokens.go:154): exercise the actual shared write-args helper and
	// occurrence measurement (measurePC11ScriptedOccurrences) against independently
	// marshaled scripted args to verify '>' is HTML-escaped to '\u003e' (+5 bytes),
	// and verify pc11ScriptedCoordinatorTurnBindingBytes computes len(rawTC)+len(body).
	actualWriteArgs, err := pc11ScriptedWriteImplArgsJSON("32k_explicit")
	testutil.FailErr(t, "pc11ScriptedWriteImplArgsJSON", err)
	expectedWriteCall := pc11ScriptedCoordinatorTurnToolCalls("implementation_long", "32k_explicit", 297, 300, 0)
	if len(expectedWriteCall) != 1 {
		t.Fatalf("expected 1 scripted write tool call, got %d", len(expectedWriteCall))
	}
	expectedWriteArgs, err := json.Marshal(expectedWriteCall[0].Args)
	testutil.FailErr(t, "marshal scripted write call args", err)
	if actualWriteArgs != string(expectedWriteArgs) || !strings.Contains(actualWriteArgs, `\u003e`) {
		t.Fatalf("pc11ScriptedWriteImplArgsJSON = %q, want json.Marshal(%q) with \\u003e", actualWriteArgs, string(expectedWriteArgs))
	}
	implOcc, err := measurePC11ScriptedOccurrences("implementation_long", "32k_explicit", "direct_claude", "", 1800, counter)
	testutil.FailErr(t, "measurePC11ScriptedOccurrences write_296 control", err)
	writeUseTok, err := counter.Count("command:" + string(expectedWriteArgs))
	testutil.FailErr(t, "count expected write tool_use", err)
	writeResBlocks, _, err := pc11ProjectCommandResultBlocksWithEffects("call_h48_write_296", "", "", 296, 1)
	testutil.FailErr(t, "project write_296 blocks", err)
	writeResTok, err := counter.Count(writeResBlocks[0])
	testutil.FailErr(t, "count write_296 result", err)
	if implOcc.writeImplTurn != writeUseTok+writeResTok {
		t.Fatalf("occ.writeImplTurn = %d, want json.Marshal tool_use (%d) + empty-stdout receipt (%d) = %d",
			implOcc.writeImplTurn, writeUseTok, writeResTok, writeUseTok+writeResTok)
	}
	sampleCalls := pc11ScriptedCoordinatorTurnToolCalls("restart_mid_session", "32k_auto", 2, 300, 1)
	rawSampleCalls, err := json.Marshal(sampleCalls)
	testutil.FailErr(t, "marshal sample read tool calls", err)
	const sampleBodyBytes = 777
	gotBindingBytes := pc11ScriptedCoordinatorTurnBindingBytes("restart_mid_session", "32k_auto", 2, 300, 1, sampleBodyBytes, pc11ScriptedOccurrenceSizes{})
	if wantBindingBytes := len(rawSampleCalls) + sampleBodyBytes; gotBindingBytes != wantBindingBytes {
		t.Fatalf("pc11ScriptedCoordinatorTurnBindingBytes = %d, want exact len(rawTC)+len(body)=%d", gotBindingBytes, wantBindingBytes)
	}
	// View-generation reset control (compaction.go:322 + stable_cutoff.go:271-272):
	// on uncompacted Boot 2 canonical turns (ord 302 protected opener + 82 exchanges
	// ord 303..466 = 164 rows > allocRows=128), holding wsStart at ord=359 (108 rows
	// <= 128) keeps ord=359, whereas clearing heldWorkOrd on cutoffViewChanged
	// recomputes from minStart (ord=303) and advances onto the 32-row grid at ord=385.
	boot2Canon := make([]pc11HistTurn, 0, 83)
	boot2Canon = append(boot2Canon, pc11HistTurn{startOrd: 302, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true})
	for i := 0; i < 81; i++ {
		boot2Canon = append(boot2Canon, pc11HistTurn{startOrd: 303 + i*2, rows: 2, bindingTokens: 226, bindingBytes: 940})
	}
	heldIdx359 := 1 + (359-303)/2 // ord=359
	if gotHeld := pc11AdvanceWorkingSetStartWithPending(boot2Canon, heldIdx359, 2, 226, 940, 128, 14745); boot2Canon[gotHeld].startOrd != 359 {
		t.Fatalf("held working set (108 rows <= 128) must hold ord=359, got ord=%d", boot2Canon[gotHeld].startOrd)
	}
	if gotReset := pc11AdvanceWorkingSetStartWithPending(boot2Canon, 1, 2, 226, 940, 128, 14745); boot2Canon[gotReset].startOrd != 385 {
		t.Fatalf("cutoffViewChanged reset on uncompacted Boot 2 originals (164 rows > 128) must advance to ord=385, got ord=%d", boot2Canon[gotReset].startOrd)
	}
	// Tighter foreground fit -> subsequent background scheduling control
	// (stable_cutoff.go:414-437 noteFit): before any view generation reset, a
	// foreground fit advancing heldFitStart to ord=32 must feed heldWorkOrd=32
	// forward so the next BG_PAGE retains ord=32 (not the old pre-fit ord=4) and
	// exposes the omitted prefix for background summarization.
	fgCanon := make([]pc11HistTurn, 25)
	fgCanon[0] = pc11HistTurn{startOrd: 3, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true}
	for i := 1; i < len(fgCanon); i++ {
		fgCanon[i] = pc11HistTurn{startOrd: 2 + i*2, rows: 2, bindingTokens: 350, bindingBytes: 1450}
	}
	preFitWorkOrd := pc11ResolveWorkingSetStartOrd(fgCanon, 0, 52, 2, 350, 1450, 128, 14745)
	if preFitWorkOrd != 4 {
		t.Fatalf("pre-fit short canonical history must keep working set at ord=4, got %d", preFitWorkOrd)
	}
	postFitHeldWork := pc11NoteFitWorkingSetOrd(fgCanon, 15, preFitWorkOrd) // idx=15 -> ord=32
	if postFitHeldWork != 32 {
		t.Fatalf("noteFit must advance heldWorkOrd to tighter fit ord=32, got %d", postFitHeldWork)
	}
	nextBGWorkOrd := pc11ResolveWorkingSetStartOrd(fgCanon, postFitHeldWork, 52, 2, 350, 1450, 128, 14745)
	if nextBGWorkOrd != 32 {
		t.Fatalf("subsequent BG_PAGE before generation reset must preserve tighter heldWorkOrd=32, got %d", nextBGWorkOrd)
	}
	if wsIdx := pc11MapWorkingSetIndex(fgCanon, nextBGWorkOrd); wsIdx != 15 {
		t.Fatalf("mapped working-set index for ord=32 = %d, want 15", wsIdx)
	}
	// Live applyViewWithSnapshot cutoffViewChanged control (projection.go:256-289 +
	// stable_cutoff.go:271-283): pre-publish supplied history (ord 302 intent +
	// 66 prior exchanges ord 331..462 + 2 pending rows ord 463..464 = 134 rows > 128)
	// hits cutoffViewChanged (held=0), computes and persists workStart=385 in the
	// same update, so the next BG_PAGE on the compacted view (110 rows) reads
	// heldWorkOrd=385.
	prePublishBoot2 := make([]pc11HistTurn, 0, 68)
	prePublishBoot2 = append(prePublishBoot2,
		pc11HistTurn{startOrd: 0, rows: 2, bindingTokens: 400, bindingBytes: 1600, isSummary: true},
		pc11HistTurn{startOrd: 302, rows: 1, bindingTokens: 20, bindingBytes: 80, isProtectedIntent: true},
	)
	for i := 0; i < 66; i++ {
		prePublishBoot2 = append(prePublishBoot2, pc11HistTurn{startOrd: 331 + i*2, rows: 2, bindingTokens: 226, bindingBytes: 940})
	}
	if gotApplyOrd := pc11ResolveWorkingSetStartOrd(prePublishBoot2, 0, 463, 2, 226, 940, 128, 14745); gotApplyOrd != 385 {
		t.Fatalf("applyViewWithSnapshot cutoffViewChanged on pre-publish history (134 rows > 128) must compute and persist ord=385, got %d", gotApplyOrd)
	}

	// Working-set post-append + 32-row grid anchor control (stable_cutoff.go:88-113):
	// 64 body turns (128 rows, ord 2..129) fit within allocRows=128 before append,
	// but adding 2 pending rows (total 130 > 128) must advance and snap to the
	// PrefixGridRowStep=32 canonical ordinal boundary (startOrd == 32, index 16).
	wsGridTurns := make([]pc11HistTurn, 65)
	wsGridTurns[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 18, isProtectedIntent: true}
	for i := 1; i < len(wsGridTurns); i++ {
		wsGridTurns[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 226}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsGridTurns, 1, 0, 0, 0, 128, 16384); got != 1 {
		t.Fatalf("pre-append 128-row working set must hold at 1, got %d", got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsGridTurns, 1, 2, 226, 0, 128, 16384); got != 16 || wsGridTurns[got].startOrd != 32 {
		t.Fatalf("post-append 130-row working set must snap to 32-row grid anchor (idx=16 ord=32), got idx=%d ord=%d", got, wsGridTurns[got].startOrd)
	}
	// Negative control 1 (sparse history): an ordinal gap in [floor..end) disables
	// denseGridAnchorEligible backward snapping (stable_cutoff.go:145,175-185).
	wsSparseTurns := slices.Clone(wsGridTurns)
	for i := 30; i < len(wsSparseTurns); i++ {
		wsSparseTurns[i].startOrd += 4
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsSparseTurns, 1, 2, 226, 0, 128, 16384); got != 18 {
		t.Fatalf("sparse history must reject backward grid snap and keep pick=18, got %d", got)
	}
	// Negative control 2 (token-limited short window): 26 turns (i=1..25, 411 tok each)
	// with allocTokens=6000 -> floor=13 (floorRows=28 including pending < 32+2=34,
	// gridWindowCapable=false) and pick=17 (ord=34). An eligible anchor at ord=32 (idx=16)
	// exists except for window size, so the unsnapped pick=17 must be returned.
	wsShortTurns := make([]pc11HistTurn, 26)
	wsShortTurns[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsShortTurns); i++ {
		wsShortTurns[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 411}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsShortTurns, 1, 2, 411, 0, 128, 6000); got != 17 {
		t.Fatalf("token-limited short window (floorRows < 34) must keep unsnapped pick=17, got idx=%d (ord=%d)", got, wsShortTurns[got].startOrd)
	}
	// Negative control 3 (half-reserve boundary with floor < anchor < pick and dense history):
	// 39 turns (i=1..39, 400 tok each) + pending 400 = 16000 tok; suffix at index i costs
	// (40-i+1)*400, so anchor=16 (ord=32) costs 25*400=10000; reserve=2048, halfReserve=1024.
	// - allocTokens=11023: headroom=1023 < 1024 -> rejects backward snap, keeps pick=19.
	// - allocTokens=11024: headroom=1024 >= 1024 -> accepts backward snap to idx=16 (ord=32).
	wsTightRes := make([]pc11HistTurn, 40)
	wsTightRes[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsTightRes); i++ {
		wsTightRes[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 400}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsTightRes, 1, 2, 400, 0, 128, 11023); got != 19 {
		t.Fatalf("insufficient half-reserve (1023 < 1024) must reject backward snap and keep pick=19, got idx=%d", got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsTightRes, 1, 2, 400, 0, 128, 11024); got != 16 || wsTightRes[got].startOrd != 32 {
		t.Fatalf("sufficient half-reserve (1024 >= 1024) must accept backward snap to idx=16 (ord=32), got idx=%d (ord=%d)", got, wsTightRes[got].startOrd)
	}
	// Negative control 4 (protected-only overflow): when only the protected latest exchange
	// fits within alloc, advance to len(histTurns) with pending or len(histTurns)-1 without.
	wsProtOnly := []pc11HistTurn{
		{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true},
		{startOrd: 2, rows: 2, bindingTokens: 400},
		{startOrd: 4, rows: 2, bindingTokens: 400},
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsProtOnly, 1, 2, 400, 0, 128, 500); got != len(wsProtOnly) {
		t.Fatalf("pending protected-only overflow must advance to len(histTurns)=%d, got %d", len(wsProtOnly), got)
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsProtOnly, 1, 0, 0, 0, 128, 500); got != len(wsProtOnly)-1 {
		t.Fatalf("non-pending protected-only overflow must advance to len(histTurns)-1=%d, got %d", len(wsProtOnly)-1, got)
	}
	// Exact bindingBytes control (canonical_window.go:353-369): tool-call JSON bytes
	// exceeding tokens*4 trigger cutoffLimitBytes even when rows and tokens stay within alloc.
	wsByteBound := make([]pc11HistTurn, 11)
	wsByteBound[0] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 20, isProtectedIntent: true}
	for i := 1; i < len(wsByteBound); i++ {
		wsByteBound[i] = pc11HistTurn{startOrd: i * 2, rows: 2, bindingTokens: 200, bindingBytes: 900}
	}
	// 10 turns * 200 tok = 2000 <= 2100 tok, 20 rows <= 128 rows,
	// but 10 * 900 B = 9000 B > allocBytes (2100*4 = 8400 B).
	if got := pc11AdvanceWorkingSetStartWithPending(wsByteBound, 1, 0, 0, 0, 128, 2100); got <= 1 {
		t.Fatalf("bindingBytes exceeding allocBytes (9000 > 8400) must advance working set despite tokens <= allocTokens, got %d", got)
	}
	// Post-compaction protected-opener exclusion control (working_set.go:212-216):
	// after summary sits at idx 0 and protected opener (ord=1) at idx 1, dense body
	// starting at idx 2 (ord=64..) must exclude opener and still allow dense 32-row grid snap.
	wsPostCompact := make([]pc11HistTurn, 66)
	wsPostCompact[0] = pc11HistTurn{startOrd: 0, rows: 2, bindingTokens: 400, isSummary: true}
	wsPostCompact[1] = pc11HistTurn{startOrd: 1, rows: 1, bindingTokens: 18, isProtectedIntent: true}
	for i := 2; i < len(wsPostCompact); i++ {
		wsPostCompact[i] = pc11HistTurn{startOrd: 64 + (i-2)*2, rows: 2, bindingTokens: 226}
	}
	if got := pc11AdvanceWorkingSetStartWithPending(wsPostCompact, 1, 2, 226, 0, 128, 16384); got != 18 || wsPostCompact[got].startOrd != 96 {
		t.Fatalf("post-compaction working set must skip protected opener (ord=1) and snap dense body to ord=96 (idx=18), got idx=%d ord=%d", got, wsPostCompact[got].startOrd)
	}
	// Tight-boundary omission-refit control (deterministic_fit.go:30 + request_fit.go:491-507):
	// use minTailRows=4 (blockCap=1 on 6 body rows) so 32-row block rounding cannot
	// mask the drop count; at fgBudget=950, pass 0 (om=0) drops 1 turn (820 <= 850),
	// then pass 1 with active omission (om=74) + trimNoticeTokens=100 (passBudget=776)
	// forces a 2nd drop (dropWithTrim=2), while trimNoticeTokens=0 (passBudget=876)
	// stays at 1 drop (dropWithoutTrim=1).
	refitTurns := []pc11HistTurn{
		{startOrd: 1, rows: 1, bindingTokens: 20, fitBindingTokens: 20, capTokens: 20, minTokens: 20, isProtectedIntent: true},
		{startOrd: 2, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
		{startOrd: 4, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
		{startOrd: 6, rows: 2, bindingTokens: 400, fitBindingTokens: 400, capTokens: 400, minTokens: 400},
	}
	_, _, _, _, _, dropWithTrim, _, omWithTrim, _, err := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 0, refitTurns, 1220, 1220, 1220, 7,
		950, 0, 100, 0, 0, 256, 4, counter,
	)
	testutil.FailErr(t, "pc11ForegroundFitWithOmissionRefit with trim notice", err)
	_, _, _, _, _, dropWithoutTrim, _, omWithoutTrim, _, err := pc11ForegroundFitWithOmissionRefit(
		refitTurns, 0, 0, refitTurns, 1220, 1220, 1220, 7,
		950, 0, 0, 0, 0, 256, 4, counter,
	)
	testutil.FailErr(t, "pc11ForegroundFitWithOmissionRefit without trim notice", err)
	if omWithTrim <= 0 || omWithoutTrim <= 0 || dropWithTrim != 2 || dropWithoutTrim != 1 {
		t.Fatalf("expected trimNoticeTokens deduction alongside active omission notice (om=%d/%d) to yield withTrim=2 withoutTrim=1, got %d/%d",
			omWithTrim, omWithoutTrim, dropWithTrim, dropWithoutTrim)
	}
	if strings.TrimSpace(wfBlock) == "" {
		t.Fatalf("expected non-empty active-workflow inject for build surface implement_investigate")
	}
	spawnBlock, err := pc11RenderImplementSpawnInject("implement_investigate", append(slices.Clone(buildList), "task"))
	testutil.FailErr(t, "pc11RenderImplementSpawnInject", err)
	if strings.TrimSpace(spawnBlock) == "" {
		t.Fatalf("expected non-empty implement-spawn guidance when task is offered")
	}
	if slices.Contains(buildList, "task") {
		t.Fatalf("implement_investigate floor should not include deferred task before request_tools")
	}

	// 2. Conditional source metadata on receipts (decoded JSON, not substring matching):
	//    - Ordinary non-verification command read omits source_revision/source_root_digest
	//      while retaining source_verdict="passed" (program_failure.go:15, batch_interrupted.go:101-103).
	//    - Non-command generic tool (e.g. write_file) retains source_revision and source_root_digest
	//      (batch_interrupted.go:97).
	//    - Both carry host-assigned 13-char NewToolCallID shape ("call_" + 8 hex).
	type decodedToolFeedback struct {
		Invocation struct {
			ID               string `json:"id"`
			Tool             string `json:"tool"`
			ToolCallID       string `json:"tool_call_id"`
			Status           string `json:"status"`
			Invoked          bool   `json:"invoked"`
			SourceRevision   string `json:"source_revision"`
			SourceRootDigest string `json:"source_root_digest"`
			SourceVerdict    string `json:"source_verdict"`
		} `json:"invocation"`
	}
	decodeInvocation := func(projected string) decodedToolFeedback {
		t.Helper()
		const marker = `{"invocation":`
		idx := strings.LastIndex(projected, marker)
		if idx < 0 {
			t.Fatalf("projected tool message missing tool_feedback invocation JSON: %s", projected)
		}
		dec := json.NewDecoder(strings.NewReader(projected[idx:]))
		var out decodedToolFeedback
		if err := dec.Decode(&out); err != nil {
			t.Fatalf("decode tool_feedback invocation JSON: %v", err)
		}
		return out
	}
	wantCallIDLen := len(providerwire.NewToolCallID())
	cmdBlocks, _, err := pc11ProjectCommandResultBlocksForRead("call_rb_002", "pkg/mod002.go", "package h48pkg\nfunc H48Anchor002() string { return \"v-002\" }\n", 2)
	testutil.FailErr(t, "pc11ProjectCommandResultBlocksForRead", err)
	cmdInv := decodeInvocation(cmdBlocks[0]).Invocation
	if cmdInv.SourceRevision != "" || cmdInv.SourceRootDigest != "" {
		t.Fatalf("ordinary command read should omit source_revision/source_root_digest, got rev=%q digest=%q", cmdInv.SourceRevision, cmdInv.SourceRootDigest)
	}
	if cmdInv.SourceVerdict != api.SourceVerdictPassed {
		t.Fatalf("ordinary command read source_verdict = %q, want %q", cmdInv.SourceVerdict, api.SourceVerdictPassed)
	}
	if len(cmdInv.ToolCallID) != wantCallIDLen {
		t.Fatalf("ordinary command read tool_call_id = %q (len=%d), want host NewToolCallID len=%d", cmdInv.ToolCallID, len(cmdInv.ToolCallID), wantCallIDLen)
	}
	genBlocks, err := pc11ProjectGenericToolBlocks("write_file", "call_h48_write", `{"path":"pkg/impl.go","status":"ok"}`)
	testutil.FailErr(t, "pc11ProjectGenericToolBlocks", err)
	genInv := decodeInvocation(genBlocks[0]).Invocation
	if genInv.SourceRevision == "" || genInv.SourceRootDigest == "" {
		t.Fatalf("non-command tool receipt should retain source_revision and source_root_digest, got rev=%q digest=%q", genInv.SourceRevision, genInv.SourceRootDigest)
	}
	if len(genInv.ToolCallID) != wantCallIDLen {
		t.Fatalf("non-command tool tool_call_id = %q (len=%d), want host NewToolCallID len=%d", genInv.ToolCallID, len(genInv.ToolCallID), wantCallIDLen)
	}

	// 3. Scripted compaction continuation populates Execution on command sources
	//    so HasRecordedDetail() is true and RenderContinuation can describe each result.
	dropped := []pc11HistTurn{
		{capTokens: 350, bindingTokens: 370, startOrd: 4, modIdx: 1, readIdx: 1, rows: 2},
		{capTokens: 350, bindingTokens: 370, startOrd: 6, modIdx: 2, readIdx: 2, rows: 2},
	}
	cont, bindTok, fitBindTok, wireTok, err := pc11RenderScriptedCompactionReplacement(131072, nil, dropped, counter)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement", err)
	// 2 dropped read turns -> 4 sources (assistant + tool per turn).
	if len(cont.Sources) != 4 || cont.Sources[0].HasRecordedDetail() || !cont.Sources[1].HasRecordedDetail() ||
		cont.Sources[1].Execution == nil ||
		cont.Sources[1].Execution.SourceVerdict != api.SourceVerdictPassed ||
		cont.Sources[1].Execution.ProgramState != "completed" ||
		cont.Sources[1].Execution.ExitCode == nil || *cont.Sources[1].Execution.ExitCode != 0 {
		t.Fatalf("continuation sources missing assistant/tool pair or recorded execution details: %+v", cont.Sources)
	}
	if bindTok <= 0 || fitBindTok <= bindTok || wireTok <= 0 {
		t.Fatalf("expected projected fitBindTok (%d) > unprojected bindTok (%d) > 0 and wireTok (%d) > 0", fitBindTok, bindTok, wireTok)
	}
	// Unit-separation control: changing simulator billing counter
	// units changes wireTok ONLY and must leave canonical bindingTok and projected
	// fitBindingTok bit-for-bit identical so billing units never shift a fit boundary.
	altCounter := promptcachesim.NewFixtureCounter("pc11-cmd-proj-alt-char2", func(s string) int {
		return max(1, len(s)/2)
	})
	_, altBindTok, altFitBindTok, altWireTok, err := pc11RenderScriptedCompactionReplacement(131072, nil, dropped, altCounter)
	testutil.FailErr(t, "pc11RenderScriptedCompactionReplacement alt counter", err)
	if altBindTok != bindTok || altFitBindTok != fitBindTok {
		t.Fatalf("changing billing counter shifted host binding/fit units: bind %d->%d, fitBind %d->%d",
			bindTok, altBindTok, fitBindTok, altFitBindTok)
	}
	if altWireTok == wireTok {
		t.Fatalf("expected alt billing counter to change wireTok, got identical %d", altWireTok)
	}
	// Verify recall toolreach carries projected schemas enabling query/history/record
	// recovery clauses (compaction/continuation-record.md:23,30) and renders strictly
	// larger continuation than schema-less Offered(["recall"]).
	recallReach, err := pc11RecallToolReach()
	testutil.FailErr(t, "pc11RecallToolReach", err)
	noSchemaReach := toolreach.Offered([]string{"recall"})
	for _, field := range []string{"query", "history", "history.message_id"} {
		if !recallReach.AcceptsField("recall", field) {
			t.Fatalf("pc11RecallToolReach missing recall schema field %q", field)
		}
		if noSchemaReach.AcceptsField("recall", field) {
			t.Fatalf("schema-less Offered([recall]) unexpectedly accepted field %q", field)
		}
	}
	noSchemaCtx := toolreach.WithRequest(context.Background(), noSchemaReach)
	noSchemaRendered, err := compaction.RenderContinuation(noSchemaCtx, cont, true, 0)
	testutil.FailErr(t, "RenderContinuation without schemas", err)
	schemaCtx := toolreach.WithRequest(context.Background(), recallReach)
	schemaRendered, err := compaction.RenderContinuation(schemaCtx, cont, true, 0)
	testutil.FailErr(t, "RenderContinuation with schemas", err)
	if len(schemaRendered) <= len(noSchemaRendered) {
		t.Fatalf("expected schema-backed recall continuation (%d bytes) > schema-less (%d bytes)", len(schemaRendered), len(noSchemaRendered))
	}

	// Verify stable standing steps under 32k_auto (worker_fanout worker step 2 and
	// review_short coordinator step 2) carry authorizedStandingTransition == false
	// and WriteByTTL[1h] == 0, and reject unearned 1h standing writes (conserving
	// TotalInput / SerializedInputTokens by reclassifying Read -> WriteByTTL[1h]
	// and asserting targeted I10 write_ttl_mismatch/write_ttl_exceeded at the step),
	// while confirming WorkerTaskFinished kick size is invariant across completion order.
	wfCfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	wfManifests, err := BuildAllowanceMatrix(wfCfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	wfManifest, err := lookupAllowanceManifest(wfManifests, "worker_fanout", "32k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest worker_fanout/32k_auto", err)
	wfSched := mustSyntheticTariff(t)
	wfProf := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", wfSched)
	wfWin := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
	wfLabel := "worker_fanout/32k_auto/direct_claude"
	wfPlan, err := buildPC11ScriptedWorkloadPlanFromManifest("worker_fanout", wfWin, "direct_claude", "claude-sonnet-4-6", wfCfg, wfManifest, wfProf, wfSched, counter)
	testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest worker_fanout direct_claude", err)
	wfAligned := make([]pc11AlignedStep, 0, len(wfPlan.steps))
	for i, ps := range wfPlan.steps {
		wfAligned = append(wfAligned, pc11AlignedStep{
			planStep:  ps,
			logicalID: fmt.Sprintf("wf-ctrl-%02d", i+1),
			stepIndex: i + 1,
			route:     "/messages",
			model:     "claude-sonnet-4-6",
		})
	}
	wfRefSteps, wfTierBounds := buildPC11ReferenceStepsFromPlan(wfPlan, wfAligned, wfProf, wfSched)
	worker2Idx := -1
	for i, rs := range wfRefSteps {
		if rs.ProducerKind == modelcall.ProducerWorker && wfAligned[i].planStep.occurrenceIndex == 2 && worker2Idx < 0 {
			worker2Idx = i
		}
	}
	if worker2Idx < 0 {
		t.Fatalf("expected worker_fanout worker step 2 in plan")
	}
	if wfTierBounds[wfRefSteps[worker2Idx].LogicalID].authorizedStandingTransition {
		t.Fatalf("worker_fanout worker step 2 must be a stable standing step")
	}
	if wfRefSteps[worker2Idx].ReferenceBins.WriteByTTL[time.Hour] != 0 {
		t.Fatalf("worker_fanout worker step 2 must allow 0 1h standing write, got %d", wfRefSteps[worker2Idx].ReferenceBins.WriteByTTL[time.Hour])
	}
	makeValidObs := func(steps []WorkloadStepSpec) []CandidateStepObservation {
		obs := make([]CandidateStepObservation, len(steps))
		for i, rs := range steps {
			writes := make(map[time.Duration]int, len(rs.ReferenceBins.WriteByTTL))
			totalW := 0
			for ttl, n := range rs.ReferenceBins.WriteByTTL {
				writes[ttl] = n
				totalW += n
			}
			// Keep synthetic standing/history reads at EligibleDemand so TotalInput
			// stays strictly within the 32k_auto SessionUsableInput (24576) cap.
			readTok := rs.EligibleStandingDemand + rs.EligibleHistoryDemand
			if readTok < rs.MinReadFloor {
				readTok = rs.MinReadFloor
			}
			// Ensure write + read + uncached never exceeds SessionUsableInput on cold
			// authorized-transition steps where ReferenceBins.WriteByTTL[1h] uses the cap.
			if maxW := rs.SessionUsableInput - readTok - rs.ReferenceBins.Uncached; totalW > maxW && maxW >= 0 {
				excess := totalW - maxW
				if w1h := writes[time.Hour]; w1h >= excess {
					writes[time.Hour] = w1h - excess
					totalW -= excess
				}
			}
			hits := make(map[string]bool, len(rs.RequiredTierHits))
			for _, tier := range rs.RequiredTierHits {
				hits[tier] = true
			}
			totalIn := readTok + totalW + rs.ReferenceBins.Uncached
			obs[i] = CandidateStepObservation{
				LogicalID:    rs.LogicalID,
				AttemptIndex: 1,
				StepIndex:    rs.StepIndex,
				CallID:       rs.LogicalID,
				ProducerKind: rs.ProducerKind,
				Route:        rs.Route,
				Model:        rs.Model,
				Bins: promptcachesim.BillingBins{
					TotalInput: totalIn,
					Read:       readTok,
					WriteByTTL: writes,
					Uncached:   rs.ReferenceBins.Uncached,
				},
				TierHits:                    hits,
				WrittenEligibleContentUnits: totalW,
				SerializedInputTokens:       totalIn,
			}
		}
		return obs
	}
	baseReport := EvaluateWorkloadCost(wfLabel, wfRefSteps, makeValidObs(wfRefSteps))
	if len(baseReport.Violations) != 0 {
		t.Fatalf("expected valid synthetic worker_fanout/32k_auto observations to pass with 0 violations, got %+v", baseReport.Violations)
	}
	hasTTLViolationAt := func(rep WorkloadCostReport, wantStep int) bool {
		for _, v := range rep.Violations {
			if v.StepIndex == wantStep && v.Invariant == "I10" && (v.Cause == "write_ttl_mismatch" || v.Cause == "write_ttl_exceeded") {
				return true
			}
		}
		return false
	}
	excessWorkerObs := makeValidObs(wfRefSteps)
	if excessWorkerObs[worker2Idx].Bins.Read < 256 {
		t.Fatalf("expected worker step 2 positive read balance >= 256 before reclassification, got %d", excessWorkerObs[worker2Idx].Bins.Read)
	}
	excessWorkerObs[worker2Idx].Bins.Read -= 256
	excessWorkerObs[worker2Idx].Bins.WriteByTTL[time.Hour] = 256
	excessWorkerObs[worker2Idx].WrittenEligibleContentUnits += 256
	excessWorkerReport := EvaluateWorkloadCost(wfLabel, wfRefSteps, excessWorkerObs)
	if !hasTTLViolationAt(excessWorkerReport, wfRefSteps[worker2Idx].StepIndex) {
		t.Fatalf("expected I10 write_ttl_mismatch/write_ttl_exceeded at stable worker_fanout worker step %d, got %+v",
			wfRefSteps[worker2Idx].StepIndex, excessWorkerReport.Violations)
	}
	kickRoot := configlayout.FindModuleRoot()
	if kickRoot == "" {
		t.Fatal("configlayout.FindModuleRoot returned empty")
	}
	kickEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickRoot})
	var kickSizes []int
	for _, spec := range []struct{ worker, file, anchor, handle string }{
		{"worker-a", "worker_a.go", "WorkerAnchorA", "00000000-0000-4000-8000-000000000091"},
		{"worker-b", "worker_b.go", "WorkerAnchorB", "00000000-0000-4000-8000-000000000092"},
		{"worker-c", "worker_c.go", "WorkerAnchorC", "00000000-0000-4000-8000-000000000093"},
	} {
		brief := fmt.Sprintf("Inspected %s and verified %s.", spec.file, spec.anchor)
		proof := workercompletion.WorkerCompletionProof{SurveyTools: []string{"command"}, ReceiptCount: 1}
		rep := workercompletion.EnrichWorkerCompletionReport(workercompletion.WorkerCompletionReport{
			LegStatus: "complete", Brief: brief, ObjectivesMet: []string{"inspect " + spec.file},
		}, proof, string(api.WorkerSummaryStatusComplete))
		dig := workercompletion.FormatWorkerDigest(orchestration.ProfileRepoResearcher, spec.worker, string(api.WorkerSummaryStatusComplete), brief, proof, rep)
		rendered, rErr := kickEngine.Render(context.Background(), "guidance/coordinator-worker-task-finished", map[string]any{
			"progress_closure_armed":      true,
			"progress_open_items":         1,
			"profile_has_update_progress": true,
			"profile_has_wait":            true,
			"profile_has_task":            true,
			"siblings_in_flight":          0,
			"results_pending":             0,
			"worker_digest":               dig,
			"worker_result": map[string]any{
				"worker":        spec.worker,
				"leg_status":    "complete",
				"result_handle": spec.handle,
				"acknowledged":  false,
			},
		})
		testutil.FailErr(t, "render WorkerTaskFinished "+spec.worker, rErr)
		tok, cErr := counter.Count(strings.TrimSpace(rendered))
		testutil.FailErr(t, "count WorkerTaskFinished "+spec.worker, cErr)
		kickSizes = append(kickSizes, tok)
	}
	if kickSizes[0] == 0 || kickSizes[0] != kickSizes[1] || kickSizes[1] != kickSizes[2] {
		t.Fatalf("expected WorkerTaskFinished kick size invariant across completion order, got %v", kickSizes)
	}
}

// TestPC11BackgroundUnderTargetAndBillingInvariance verifies:
//  1. Canonical under_target suppression (compaction.go:80-90, compactor.go:119-122,
//     attempt_control.go:136-145): high calibrated usage with
//     nonempty eligible history, no row pressure, and canonical tokens <= targetTokens
//     returns reason="under_target" and suppresses repeat attempts for 32 rows;
//     row pressure overrides maxTokens to workingTokens-1 so adoption can proceed.
//  2. Downstream billing-unit invariance: replacing the simulator
//     billing counter (char/2) in buildPC11ScriptedWorkloadPlanFromManifest changes
//     wire billing caps ONLY and leaves authorizedCutSteps bit-for-bit identical.
func TestPC11BackgroundUnderTargetAndBillingInvariance(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	policy := pc11DeclaredCompactionPolicy{
		budgetTriggerPct:         45,
		targetTokensPct:          35,
		hardCeilingPct:           85,
		pruneProtectTailMessages: 8,
		keepRecentMessages:       16,
		messageSlice:             80,
		summaryMessageTokens:     512,
		sessionMinSavingsTokens:  256,
		minSavingsPct:            25,
	}
	// 1. High calibrated usage (32k * 45% = 14745 crossed via large standing overhead),
	// nonempty eligible slice (10 turns = 20 rows before wsStart), no row pressure,
	// canonical workingTokens = 9410 <= targetTokens = 11468 -> under_target + suppress.
	turns := make([]pc11HistTurn, 0, 26)
	turns = append(turns, pc11HistTurn{capTokens: 160, bindingTokens: 160, rows: 1, isProtectedIntent: true})
	for i := 0; i < 25; i++ {
		turns = append(turns, pc11HistTurn{capTokens: 370, bindingTokens: 370, rows: 2})
	}
	workingTokens := 160 + 25*370 // 9410 <= 11468
	workingRows := 1 + 25*2       // 51
	targetTokens := 32768 * 35 / 100
	calBudget := pc11BackgroundBudgetTokens(true, workingTokens, 32000, 18000, 32768)
	if calBudget*100 < 32768*45 {
		t.Fatalf("expected calibrated budget %d to cross 45%% of 32768", calBudget)
	}
	drops, adopt, suppress, reason := pc11EvaluateBackgroundCompactionAttempt(
		workingTokens, workingRows, targetTokens, false, turns, 12, policy,
	)
	if adopt || drops != 0 || !suppress || reason != "under_target" {
		t.Fatalf("under_target control: got drops=%d adopt=%v suppress=%v reason=%q, want 0/false/true/under_target",
			drops, adopt, suppress, reason)
	}
	if pc11AttemptAdmitted(51, 51+30) {
		t.Fatal("expected under_target suppression to block retry at +30 rows")
	}
	if !pc11AttemptAdmitted(51, 51+32) {
		t.Fatal("expected under_target suppression to lift at +32 rows")
	}
	// Contrast: under row pressure at the same workingTokens <= targetTokens,
	// compaction.go:82 lowers maxTokens to workingTokens-1 so reduction proceeds.
	rowDrops, rowAdopt, rowSuppress, rowReason := pc11EvaluateBackgroundCompactionAttempt(
		workingTokens, workingRows, targetTokens, true, turns, 12, policy,
	)
	if !rowAdopt || rowDrops == 0 || rowSuppress || rowReason != "adopted" {
		t.Fatalf("row-pressure contrast: got drops=%d adopt=%v suppress=%v reason=%q, want >0/true/false/adopted",
			rowDrops, rowAdopt, rowSuppress, rowReason)
	}

	// 2. Reclaimable-space vs insufficient-savings suppression distinction
	//    (session_reduction.go:34-37,64-80; attempt_control.go:136-145):
	//    - Small eligible slice (200 tokens < minReplacement + 256): fails even minimal
	//      replacement -> insufficient_reclaimable_space, DOES suppress retries.
	//    - Larger eligible slice (600 tokens: clears minimal replacement + 256, but fails
	//      full 512-token rendered replacement + 256) -> insufficient_savings, does NOT suppress.
	reclaimableTurns := make([]pc11HistTurn, 0, 12)
	reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 160, bindingTokens: 160, rows: 1, isProtectedIntent: true})
	reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 200, bindingTokens: 200, rows: 2}) // eligible before wsStart=2
	for i := 0; i < 10; i++ {
		reclaimableTurns = append(reclaimableTurns, pc11HistTurn{capTokens: 1200, bindingTokens: 1200, rows: 2})
	}
	if d, a, s, r := pc11EvaluateBackgroundCompactionAttempt(12360, 23, targetTokens, false, reclaimableTurns, 2, policy); a || d != 0 || !s || r != "insufficient_reclaimable_space" {
		t.Fatalf("insufficient_reclaimable_space control: got d=%d a=%v s=%v r=%q, want 0/false/true/insufficient_reclaimable_space", d, a, s, r)
	}
	reclaimableTurns[1] = pc11HistTurn{capTokens: 600, bindingTokens: 600, rows: 2}
	if d, a, s, r := pc11EvaluateBackgroundCompactionAttempt(12760, 23, targetTokens, false, reclaimableTurns, 2, policy); a || d != 0 || s || r != "insufficient_savings" {
		t.Fatalf("insufficient_savings control: got d=%d a=%v s=%v r=%q, want 0/false/false/insufficient_savings", d, a, s, r)
	}

	// 3. Downstream billing-unit invariance across full buildPC11ScriptedWorkloadPlanFromManifest.
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	win32k := host48WindowSpec{
		ID:           "32k_auto",
		WindowTokens: 32768,
		WindowSource: compaction.WindowSourceAuto,
	}
	manifest, err := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", sched)
	stdCounter, err := promptcachesim.CounterForModel("claude-sonnet-4-6")
	testutil.FailErr(t, "CounterForModel", err)
	altCounter := promptcachesim.NewFixtureCounter("pc11-plan-alt-char2", func(s string) int {
		return max(1, len(s)/2)
	})
	planStd, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "direct_claude", "claude-sonnet-4-6", cfg, manifest, profile, sched, stdCounter)
	testutil.FailErr(t, "plan with standard counter", err)
	planAlt, err := buildPC11ScriptedWorkloadPlanFromManifest("implementation_long", win32k, "direct_claude", "claude-sonnet-4-6", cfg, manifest, profile, sched, altCounter)
	testutil.FailErr(t, "plan with alt counter", err)
	if len(planStd.authorizedCutSteps) == 0 {
		t.Fatal("expected compacting 32k_auto plan to authorize cuts")
	}
	if len(planStd.authorizedCutSteps) != len(planAlt.authorizedCutSteps) {
		t.Fatalf("billing counter changed cut count: std=%d alt=%d", len(planStd.authorizedCutSteps), len(planAlt.authorizedCutSteps))
	}
	for i := range planStd.authorizedCutSteps {
		if planStd.authorizedCutSteps[i] != planAlt.authorizedCutSteps[i] {
			t.Fatalf("billing counter shifted cut[%d]: std=%+v alt=%+v", i, planStd.authorizedCutSteps[i], planAlt.authorizedCutSteps[i])
		}
	}
	// Verify billing counter actually changed wire billing caps (not a no-op).
	if planStd.steps[2].newHistoryCapTokens == planAlt.steps[2].newHistoryCapTokens {
		t.Fatalf("expected alt billing counter to change wire newHistoryCapTokens, got identical %d", planStd.steps[2].newHistoryCapTokens)
	}

	// 4. Post-compaction spliced view.Messages shared transcript estimate control
	//    (working_set.go:233-252 planViewSplice, projection.go:155-164,293-300,
	//    request_fit.go:103, turn_request.go:184):
	//    - Turns before wsStart with endOrd <= viewCoveredThroughOrd come from
	//      view.Messages (unprojected driverTokens = 411) for BOTH request_fit and
	//      turn_request.
	//    - Turns appended AFTER viewCoveredThroughOrd (endOrd > covered) remain
	//      canonical/projected (fitDriverTokens = 356) EVEN when wsStart advances
	//      past them without another publication!
	splicedTurns := []pc11HistTurn{
		{capTokens: 765, bindingTokens: 765, fitBindingTokens: 1200, startOrd: 0, rows: 2, isSummary: true},
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 100, rows: 2}, // covered (100..101 <= 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 102, rows: 2}, // covered (102..103 <= 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 104, rows: 2}, // appended post-publication (104..105 > 103)
		{capTokens: 379, bindingTokens: 411, fitBindingTokens: 356, startOrd: 106, rows: 2}, // trailing working set
	}
	_, estNoView, projNoView, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 0)
	_, estWithCovered, projWithCovered, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 103)
	// wsStart=4 places turns 1, 2, AND post-publication turn 3 before wsStart,
	// but covered=103 caps the splice at turns 1 & 2 ONLY (delta = +2*(411-356) = +110,
	// NOT +3*55 = +165!), while visProjectedFitDriver stays at projected estNoView
	// matching Registry.RequestBudget's transcript.Project (model_metadata.go:200).
	if estWithCovered-estNoView != 2*(411-356) {
		t.Fatalf("expected covered=103 to cap splice at 2 turns (+110), got +%d", estWithCovered-estNoView)
	}
	if projNoView != estNoView || projWithCovered != estNoView {
		t.Fatalf("visProjectedFitDriver must stay projected (%d) across spliced views, got noView=%d covered=%d", estNoView, projNoView, projWithCovered)
	}
	// If covered later advances to 105 on a new publication, turn 3 enters the splice (+165).
	_, estWithNewPub, _, _, _, _, _, _ := pc11VisibleTurns(splicedTurns, 0, 4, 105)
	if estWithNewPub-estNoView != 3*(411-356) {
		t.Fatalf("expected covered=105 to include turn 3 (+165), got +%d", estWithNewPub-estNoView)
	}
	// Conservation across a mixed splice boundary: with positive
	// ordinals (100..106), the 32-row ordinal grid rounds up and drops all 3
	// unprotected turns before the trailing turn (2 spliced 411 + 1 post-publication
	// 356 = 1178), leaving postDropDriver equal to the recomputed sum over surviving
	// visible turns while leaving canonical splicedTurns unmodified.
	visMixed, mixedDriver, _, mixedCap, mixedMin, _, mixedRows, _ := pc11VisibleTurns(splicedTurns, 0, 4, 103)
	keptMixed, postDropDriver, _, _, _, droppedMixed := pc11DropForegroundFitTurns(
		visMixed, mixedDriver, mixedCap, mixedMin, mixedRows,
		mixedDriver-411, mixedRows, 2,
	)
	if droppedMixed != 3 {
		t.Fatalf("expected mixed-splice drop to drop 3 turns across 32-row grid boundary, got %d", droppedMixed)
	}
	recomputedKept := 0
	for _, kt := range keptMixed {
		recomputedKept += kt.fitDriverTokens()
	}
	wantPostDrop := mixedDriver - (2*411 + 356)
	if postDropDriver != recomputedKept || postDropDriver != wantPostDrop {
		t.Fatalf("mixed-splice conservation failed: postDropDriver=%d recomputed=%d want=%d",
			postDropDriver, recomputedKept, wantPostDrop)
	}
	if splicedTurns[1].fitBindingTokens != 356 {
		t.Fatalf("canonical splicedTurns[1].fitBindingTokens mutated to %d, want 356", splicedTurns[1].fitBindingTokens)
	}

	// 7. Synthesis settlement vs post-synthesis no-reduction (attempt_control.go:149-161):
	//    - successful synthesis (insufficient_savings handed off to synthesis
	//      which publishes -> synthesisPublished=true) clears suppression
	//      immediately (no 32-row suppression),
	//    - post-synthesis no-reduction (synthesisPublished=false, e.g.
	//      UtilityCallsDisabled) settles attemptNoReduction and suppresses
	//      until >= 32 appended rows.
	if sup := pc11SettleBackgroundAttempt(129, false, false, "insufficient_savings", true); sup != 0 || !pc11AttemptAdmitted(sup, 131) {
		t.Fatalf("successful synthesis must not suppress retries: sup=%d admitted=%t", sup, pc11AttemptAdmitted(sup, 131))
	}
	postSynthSup := pc11SettleBackgroundAttempt(129, false, false, "insufficient_savings", false)
	if postSynthSup != 129 {
		t.Fatalf("post-synthesis insufficient_savings should record passOrd=129, got %d", postSynthSup)
	}
	if pc11AttemptAdmitted(postSynthSup, 129+31) {
		t.Fatalf("post-synthesis suppression must block at +31 rows (< 32)")
	}
	if !pc11AttemptAdmitted(postSynthSup, 129+32) {
		t.Fatalf("post-synthesis suppression must resume at +32 rows (>= 32)")
	}
}
