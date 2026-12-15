package promptcache

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

const (
	pc11SyntheticStandingTokens = 4992 // 39 * 128 exact OpenAI block multiple and >2048 Anthropic min
	pc11SyntheticTurnTokens     = 128  // exact 128-token block
	pc11SyntheticTailTokens     = 2
	pc11SyntheticTitleTokens    = 9
)

type pc11SyntheticMutator struct {
	mutateStanding    func(coordStep int, standing string) string
	mutateHistory     func(coordStep int, history []string) []string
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

func buildPC11SyntheticReviewShortPlan(
	winSpec host48WindowSpec,
	routeKind, modelID string,
	manifest AllowanceManifest,
	profile promptcachesim.ResolvedProfile,
	sched promptcachesim.PriceSchedule,
) pc11ScriptedWorkloadPlan {
	coordAllow, _ := findProducerAllowance(manifest.SendInventory, modelcall.ProducerCoordinator)
	physicalResidual := max(0, manifest.Window.PhysicalWindowTokens-manifest.Window.ExpectedOutputReserve-manifest.Window.ExpectedHeadroom)
	inputs := PC11ReferenceDerivationInputs{
		Workload:                     "review_short",
		WindowMode:                   winSpec.ID,
		Route:                        routeKind,
		Model:                        modelID,
		TariffName:                   sched.Name,
		PhysicalWindowTokens:         manifest.Window.PhysicalWindowTokens,
		EffectiveLiveBudgetTokens:    manifest.Window.EffectiveLiveBudgetTokens,
		MaxForegroundInputTokens:     coordAllow.MaxInputTokensPerSend,
		PhysicalResidualTokens:       physicalResidual,
		FramingAllowanceTokens:       0,
		ScriptedStandingTokens:       pc11SyntheticStandingTokens,
		ScriptedStandingDriverTokens: pc11SyntheticStandingTokens,
		ScriptedVolatileTailTokens:   pc11SyntheticTailTokens,
		MaxLiveHistoryRows:           history.UncompactedLimit,
		MinEligiblePrefixTokens:      profile.Bounds.MinEligible,
		ExpectedCoordCalls:           40,
		ExpectedWorkerCalls:          0,
		ExpectedMinUtilityCalls:      1,
	}
	steps := make([]pc11ScriptedStepSpec, 0, 41)
	for step := 1; step <= 40; step++ {
		steps = append(steps, pc11ScriptedStepSpec{
			producer:                modelcall.ProducerCoordinator,
			occurrenceIndex:         step,
			streamKey:               "coordinator",
			checkpoint:              pc11CheckpointLabel("review_short", string(modelcall.ProducerCoordinator), step, 0),
			standingWriteCapTokens:  pc11SyntheticStandingTokens,
			minStableStandingTokens: pc11SyntheticStandingTokens,
			newHistoryCapTokens:     pc11SyntheticTurnTokens,
			minStableHistoryPerTurn: pc11SyntheticTurnTokens,
			volatileTailTokens:      pc11SyntheticTailTokens,
			stepGap:                 2 * time.Second,
		})
	}
	steps = append(steps, pc11ScriptedStepSpec{
		producer:               modelcall.ProducerSessionTitle,
		occurrenceIndex:        1,
		streamKey:              "session_title|1",
		framingAllowanceTokens: pc11SyntheticTitleTokens,
		stepGap:                2 * time.Second,
	})
	return pc11ScriptedWorkloadPlan{inputs: inputs, steps: steps}
}

func makeSyntheticCoordinatorReceipt(
	t *testing.T,
	workload string,
	coordCalls, filesRead int,
	writeVerified bool,
	winSpec host48WindowSpec,
	routeKind string,
	standingTokens int,
	turnTokensForStep func(step int) int,
	mut pc11SyntheticMutator,
) PairedCaptureReceipt {
	t.Helper()
	modelID := "claude-sonnet-4-6"
	path := "/v1/messages"
	hasVolatileTail := true
	if routeKind == "automatic_prefix" {
		modelID = "gpt-5.4"
		path = "/v1/chat/completions"
		hasVolatileTail = false
	}

	cellID := fmt.Sprintf("%s/%s/%s", workload, winSpec.ID, routeKind)
	routeID := fmt.Sprintf("pc03-h48-%s-%s-%s", workload, winSpec.ID, routeKind)
	baseStanding := strings.Repeat("abcdefgh", standingTokens/2)
	baseTime := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	exchanges := make([]PairedCapturedExchange, 0, coordCalls+1)
	history := make([]string, 0, coordCalls)
	for step := 1; step <= coordCalls; step++ {
		toks := turnTokensForStep(step)
		turnPrefix := fmt.Sprintf("turn-%03d ", step)
		padLen := max(0, toks*4-len(turnPrefix))
		history = append(history, turnPrefix+strings.Repeat("x", padLen))

		standing := baseStanding
		if mut.mutateStanding != nil {
			standing = mut.mutateStanding(step, standing)
		}
		stepHistory := append([]string(nil), history...)
		if mut.mutateHistory != nil {
			stepHistory = mut.mutateHistory(step, stepHistory)
		}
		tail := fmt.Sprintf("tail-%03d", step)
		if mut.extraTail != nil {
			if extra := mut.extraTail(step); extra != "" {
				tail += " " + extra
			}
		}

		var body json.RawMessage
		if routeKind == "automatic_prefix" {
			body = buildOpenAIWireJSON(t, modelID, standing, stepHistory, tail)
		} else {
			body = buildAnthropicWireJSONForModel(t, modelID, standing, stepHistory, tail, false)
			if mut.omitHistoryMarker != nil && mut.omitHistoryMarker(step) {
				body = stripAnthropicHistoryCacheControl(t, body)
			}
		}
		exchanges = append(exchanges, PairedCapturedExchange{
			Sequence:        step,
			Timestamp:       baseTime.Add(time.Duration(step) * 2 * time.Second).Format(time.RFC3339Nano),
			Method:          "POST",
			Path:            path,
			Route:           "POST " + path,
			RouteID:         routeID,
			Model:           modelID,
			Producer:        string(modelcall.ProducerCoordinator),
			LogicalID:       fmt.Sprintf("boot1:coord-%03d", step),
			SessionID:       "sess-" + workload,
			StepIndex:       step,
			Host:            "127.0.0.1:9999",
			RemoteAddr:      "127.0.0.1:9999",
			Headers:         map[string][]string{"Content-Type": {"application/json"}},
			RawBody:         body,
			StatusCode:      200,
			HasVolatileTail: hasVolatileTail,
		})
	}

	var titleBody json.RawMessage
	if routeKind == "automatic_prefix" {
		titleBody = buildOpenAIWireJSON(t, modelID, "generate session title", []string{"review request"}, "title")
	} else {
		titleBody = buildAnthropicWireJSONForModel(t, modelID, "generate session title", []string{"review request"}, "title", false)
	}
	exchanges = append(exchanges, PairedCapturedExchange{
		Sequence:        coordCalls + 1,
		Timestamp:       baseTime.Add(time.Duration(coordCalls+1) * 2 * time.Second).Format(time.RFC3339Nano),
		Method:          "POST",
		Path:            path,
		Route:           "POST " + path,
		RouteID:         routeID,
		Model:           modelID,
		Producer:        string(modelcall.ProducerSessionTitle),
		Purpose:         "session_title",
		LogicalID:       "boot1:title-001",
		SessionID:       "sess-" + workload,
		StepIndex:       coordCalls + 1,
		Host:            "127.0.0.1:9999",
		RemoteAddr:      "127.0.0.1:9999",
		Headers:         map[string][]string{"Content-Type": {"application/json"}},
		RawBody:         titleBody,
		StatusCode:      200,
		HasVolatileTail: hasVolatileTail,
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
			CoordinatorCalls: coordCalls,
			WorkerCalls:      0,
			UtilityCalls:     1,
			FirstCoordTools:  1,
			Completion: PairedCompletionEvidence{
				FilesRead:            filesRead,
				WriteVerified:        writeVerified,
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

func assertFixedPC11Allowed(t *testing.T, control, mutated PC11ReferenceAllowed) {
	t.Helper()
	stripObserved := func(a PC11ReferenceAllowed) PC11ReferenceAllowed {
		cp := make([]PC11ReferenceCheckpointCost, len(a.CheckpointCeilings))
		for i, c := range a.CheckpointCeilings {
			cp[i] = PC11ReferenceCheckpointCost{
				Checkpoint:    c.Checkpoint,
				StepIndex:     c.StepIndex,
				ReferenceCost: c.ReferenceCost,
			}
		}
		a.CheckpointCeilings = cp
		return a
	}
	wantJSON, err := json.Marshal(stripObserved(control))
	testutil.FailErr(t, "marshal control allowed", err)
	gotJSON, err := json.Marshal(stripObserved(mutated))
	testutil.FailErr(t, "marshal mutated allowed", err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("reference Allowed drifted under candidate mutation:\n got=%s\nwant=%s", gotJSON, wantJSON)
	}
}

func pc11PlanCoordTurnTokenLookup(plan pc11ScriptedWorkloadPlan) func(step int) int {
	byStep := make(map[int]int, plan.inputs.ExpectedCoordCalls)
	for _, s := range plan.steps {
		if s.producer == modelcall.ProducerCoordinator {
			byStep[s.occurrenceIndex] = s.newHistoryCapTokens
		}
	}
	return func(step int) int {
		if n, ok := byStep[step]; ok && n > 0 {
			return n
		}
		return pc11SyntheticTurnTokens
	}
}

func runPC11MutationSuiteForPlan(
	t *testing.T,
	winSpec host48WindowSpec,
	routeKind string,
	plan pc11ScriptedWorkloadPlan,
	sched promptcachesim.PriceSchedule,
	counter promptcachesim.UnitCounter,
	strictCostCheck bool,
) {
	t.Helper()
	turnFn := pc11PlanCoordTurnTokenLookup(plan)
	makeRec := func(mut pc11SyntheticMutator) PairedCaptureReceipt {
		return makeSyntheticCoordinatorReceipt(t, "review_short", 40, 37, false, winSpec, routeKind, pc11SyntheticStandingTokens, turnFn, mut)
	}
	control := makeRec(pc11SyntheticMutator{})
	controlRep := evaluatePC11ReferenceCeilingWithPlan(control, winSpec, routeKind, plan, sched, counter)
	if !controlRep.Passed || len(controlRep.Violations) != 0 {
		t.Fatalf("%s clean control receipt failed reference ceiling gate: %+v", routeKind, controlRep.Violations)
	}

	t.Run("replace_early_retained_history_without_cut", func(t *testing.T) {
		mutated := makeRec(pc11SyntheticMutator{
			mutateHistory: func(step int, h []string) []string {
				if step == 20 && len(h) > 0 {
					const marker = "rewritten-early-history-"
					if len(h[0]) > len(marker) {
						h[0] = marker + h[0][len(marker):]
					} else {
						h[0] = marker
					}
				}
				return h
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected unauthorized replacement of early retained history at step 20 to fail")
		}
		if !hasPC11Violation(rep.Violations, "I12", "missing_tier_hit", 20) {
			t.Fatalf("expected I12/missing_tier_hit at step 20, got %+v", rep.Violations)
		}
		if strictCostCheck && !hasPC11Violation(rep.Violations, "I18", "cumulative_cost_exceeded", 20) {
			t.Fatalf("expected I18/cumulative_cost_exceeded at step 20, got %+v", rep.Violations)
		}
	})

	t.Run("extra_unauthorized_history_item_within_cap", func(t *testing.T) {
		extraItem := strings.Repeat("unauthorized_hist ", 256) // ~1,152 tokens, well under 98,304 live cap
		mutated := makeRec(pc11SyntheticMutator{
			mutateHistory: func(step int, h []string) []string {
				if step == 15 {
					return append(h, extraItem)
				}
				return h
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected extra unauthorized history item at step 15 to fail")
		}
		if routeKind == "direct_claude" {
			if !hasPC11Violation(rep.Violations, "I11", "physical_amplification_exceeded", 15) {
				t.Fatalf("expected I11/physical_amplification_exceeded at step 15, got %+v", rep.Violations)
			}
		} else if !hasPC11Violation(rep.Violations, "I10", "uncached_surplus", 15) {
			t.Fatalf("expected I10/uncached_surplus at step 15, got %+v", rep.Violations)
		}
	})

	t.Run("extra_uncached_chunk_within_input_cap", func(t *testing.T) {
		chunk := strings.Repeat("extra_uncached_chunk ", 400) // ~2,100 tokens, well under 98,304 live cap
		mutated := makeRec(pc11SyntheticMutator{
			extraTail: func(step int) string {
				if step == 10 {
					return chunk
				}
				return ""
			},
		})
		rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
		assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
		if rep.Passed {
			t.Fatalf("expected extra uncached chunk at step 10 to fail")
		}
		if !hasPC11Violation(rep.Violations, "I10", "uncached_surplus", 10) {
			t.Fatalf("expected I10/uncached_surplus at step 10, got %+v", rep.Violations)
		}
	})

	if routeKind == "direct_claude" {
		t.Run("missing_eligible_history_tier_amid_high_reads", func(t *testing.T) {
			mutated := makeRec(pc11SyntheticMutator{
				omitHistoryMarker: func(step int) bool { return step == 20 },
			})
			rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
			if rep.Passed {
				t.Fatalf("expected missing history tier at step 20 to fail gate")
			}
			if !hasPC11Violation(rep.Violations, "I12", "missing_tier_hit", 20) {
				t.Fatalf("expected I12/missing_tier_hit at step 20, got %+v", rep.Violations)
			}
		})

		t.Run("excess_warm_writes_beyond_authorized_content", func(t *testing.T) {
			mutated := makeRec(pc11SyntheticMutator{
				mutateStanding: func(step int, standing string) string {
					if step == 15 {
						return "mutated-warm-standing " + standing
					}
					return standing
				},
			})
			rep := evaluatePC11ReferenceCeilingWithPlan(mutated, winSpec, routeKind, plan, sched, counter)
			assertFixedPC11Allowed(t, controlRep.Allowed, rep.Allowed)
			if rep.Passed {
				t.Fatalf("expected excess warm writes at step 15 to fail gate")
			}
			if !hasPC11Violation(rep.Violations, "I11", "physical_amplification_exceeded", 15) {
				t.Fatalf("expected I11/physical_amplification_exceeded at step 15, got %+v", rep.Violations)
			}
			if !hasPC11Violation(rep.Violations, "I10", "write_ttl_mismatch", 15) {
				t.Fatalf("expected I10/write_ttl_mismatch at step 15, got %+v", rep.Violations)
			}
		})
	}
}

// TestPC11IndependentReferenceCeilingMutationRejected verifies that both the
// exact synthetic scripted plan AND the production
// buildPC11ScriptedWorkloadPlanFromManifest path keep Allowed reference
// ceilings bit-for-bit fixed across all candidate mutations on both
// direct_claude and automatic_prefix routes, enforce non-degenerate cut
// schedules on constrained 32k_auto windows (rejecting pre-cut history
// rewrites), and reject worker_fanout causal ordering violations.
func TestPC11IndependentReferenceCeilingMutationRejected(t *testing.T) {
	pc11InstallScopedAnchorRegistry(t)
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	manifests, err := BuildAllowanceMatrix(cfg)
	testutil.FailErr(t, "BuildAllowanceMatrix", err)
	manifest, err := lookupAllowanceManifest(manifests, "review_short", "131k_auto")
	testutil.FailErr(t, "lookupAllowanceManifest", err)
	sched := mustSyntheticTariff(t)
	counter := promptcachesim.NewFixtureCounter("pc11-paired-replay-char4", func(s string) int {
		return max(1, len(s)/4)
	})
	winSpec := host48WindowSpec{
		ID:           "131k_auto",
		WindowTokens: 131072,
		WindowSource: compaction.WindowSourceAuto,
	}

	for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
		modelID := "claude-sonnet-4-6"
		if routeKind == "automatic_prefix" {
			modelID = "gpt-5.4"
		}
		profile := resolvePairedReplayProfile(routeKind, modelID, sched)

		t.Run("exact_script/"+routeKind, func(t *testing.T) {
			plan := buildPC11SyntheticReviewShortPlan(winSpec, routeKind, modelID, manifest, profile, sched)
			runPC11MutationSuiteForPlan(t, winSpec, routeKind, plan, sched, counter, true)
		})

		t.Run("production_manifest_plan/"+routeKind, func(t *testing.T) {
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
				"review_short", winSpec, routeKind, modelID, cfg, manifest, profile, sched, counter,
			)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest", planErr)
			runPC11MutationSuiteForPlan(t, winSpec, routeKind, plan, sched, counter, false)
		})
	}

	t.Run("constrained_32k_auto_pre_cut_history_rewrite", func(t *testing.T) {
		win32k := host48WindowSpec{ID: "32k_auto", WindowTokens: 32768, WindowSource: compaction.WindowSourceAuto}
		man32k, manErr := lookupAllowanceManifest(manifests, "implementation_long", "32k_auto")
		testutil.FailErr(t, "lookupAllowanceManifest implementation_long/32k_auto", manErr)
		for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
			t.Run(routeKind, func(t *testing.T) {
				modelID := "claude-sonnet-4-6"
				if routeKind == "automatic_prefix" {
					modelID = "gpt-5.4"
				}
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					"implementation_long", win32k, routeKind, modelID, cfg, man32k, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest 32k_auto", planErr)

				// Derive expected first compaction/overflow independently from the
				// declared compaction.yaml + working_set + request_fit policy.
				compPolicy, polErr := pc11LoadDeclaredCompactionPolicy(cfg)
				testutil.FailErr(t, "pc11LoadDeclaredCompactionPolicy", polErr)
				configuredHardCeiling := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
				hardCeiling := configuredHardCeiling
				targetTokens := man32k.Window.EffectiveLiveBudgetTokens * compPolicy.targetTokensPct / 100
				wsAllocRows, wsAllocTokens := pc11ActiveWorkingSetAlloc(man32k.Window.EffectiveLiveBudgetTokens, hardCeiling, targetTokens)
				src32k, srcErr := measurePC11ExecutableScriptedSources("implementation_long", "32k_auto", routeKind, cfg, profile, counter)
				if srcErr != nil {
					t.Fatalf("measure scripted sources for %s: %v", routeKind, srcErr)
				}
				fitFrameBase := min(src32k.fitStandingPromptOnly+src32k.fitPreHistoryAgentsMD+src32k.coordFitToolsOnly, plan.inputs.MaxForegroundInputTokens) + src32k.fitVolatileTailBase + src32k.fitTurnStatePending
				expectedFirstCut := 0
				var simTurns []pc11HistTurn
				accHist := 0
				accFitHist := 0
				accHistCap := 0
				accRows := 0
				wsStart := 0
				prevRep := 0
				prevTrans := 0
				for _, ps := range plan.steps {
					if ps.producer != modelcall.ProducerCoordinator {
						continue
					}
					stepRows := pc11ScriptedStepInputRows("implementation_long", ps.occurrenceIndex)
					if len(simTurns) > 1 {
						wsStart = pc11AdvanceWorkingSetStart(simTurns, wsStart, wsAllocRows, wsAllocTokens)
					}
					calActive := ps.occurrenceIndex > 1
					stepBind := ps.newHistoryBindingTokens
					if stepBind <= 0 {
						stepBind = ps.newHistoryCapTokens
					}
					stepFitBind := ps.newHistoryFitBindingTokens
					if stepFitBind <= 0 {
						stepFitBind = stepBind
					}
					frameMsgCnt := 6 // standing + procedures + agentsMDIndex + preHistoryAgentsMD + board + activeWorkflow
					if src32k.fitTurnStatePending > 0 {
						frameMsgCnt++
					}
					stepTCDelta := pc11ScriptedCoordinatorTurnReqEstTCDelta("implementation_long", "32k_auto", ps.occurrenceIndex, plan.inputs.ExpectedCoordCalls, max(1, ps.occurrenceIndex-1))
					totalMsgs := accRows + stepRows
					toolCallMsgs := 0
					histTCDelta := 0
					for _, st := range simTurns {
						if st.reqEstTCDelta > 0 {
							toolCallMsgs++
							histTCDelta += st.reqEstTCDelta
						}
					}
					if stepTCDelta > 0 {
						toolCallMsgs++
						histTCDelta += stepTCDelta
					}
					histOver := totalMsgs*16 + (totalMsgs - toolCallMsgs) + histTCDelta
					fgFit, _, _ := pc11ForegroundFitTriggerCalibratedWithWindow(
						calActive, fitFrameBase, accFitHist, stepFitBind, hardCeiling, plan.inputs.PhysicalResidualTokens,
						man32k.Window.PhysicalWindowTokens, man32k.Window.ExpectedHeadroom, man32k.Window.ExpectedOutputReserve,
						prevRep, prevTrans, src32k.coordFitToolsOnly, frameMsgCnt*17, histOver, 0,
					)
					workingTok := accHist + stepBind
					workingRowCnt := accRows + stepRows
					budgetEst := pc11BackgroundBudgetTokens(calActive, workingTok, prevRep, prevTrans, man32k.Window.EffectiveLiveBudgetTokens)
					_, rowTrig, _, bgElig := pc11DeclaredCompactionTrigger(
						budgetEst, man32k.Window.EffectiveLiveBudgetTokens, hardCeiling,
						workingRowCnt+2, workingRowCnt+2, plan.inputs.MaxLiveHistoryRows, compPolicy,
					)
					if ps.occurrenceIndex == 1 {
						bgElig = false
					}
					adoptBg := false
					if !fgFit && bgElig {
						_, adoptBg, _, _ = pc11EvaluateBackgroundCompactionAttempt(workingTok, workingRowCnt, targetTokens, rowTrig, simTurns, wsStart, compPolicy)
					}
					if fgFit || adoptBg {
						expectedFirstCut = ps.occurrenceIndex
						break
					}
					stepOAI := pc11ScriptedCoordinatorTurnOAIToolExtra("implementation_long", ps.occurrenceIndex, plan.inputs.ExpectedCoordCalls, src32k.occ)
					if ps.occurrenceIndex == 1 {
						simTurns = append(simTurns, pc11HistTurn{capTokens: ps.newHistoryCapTokens, minTokens: ps.minStableHistoryPerTurn, bindingTokens: stepBind, fitBindingTokens: stepFitBind, oaiToolExtra: stepOAI, reqEstTCDelta: stepTCDelta, rows: stepRows, isProtectedIntent: true})
					} else {
						simTurns = append(simTurns, pc11HistTurn{capTokens: ps.newHistoryCapTokens, minTokens: ps.minStableHistoryPerTurn, bindingTokens: stepBind, fitBindingTokens: stepFitBind, oaiToolExtra: stepOAI, reqEstTCDelta: stepTCDelta, rows: stepRows})
					}
					accHist += stepBind
					accFitHist += stepFitBind
					accHistCap += ps.newHistoryCapTokens
					accRows += stepRows
					oaiEx := 0
					if routeKind == "automatic_prefix" {
						// ps.newHistoryCapTokens already includes per-turn stepOAIToolExtra
						// on automatic_prefix, so add only the tool-schema wrapper delta here.
						oaiEx = src32k.openaiToolsWrapperDelta
					}
					prevTrans = src32k.fitStandingPromptOnly + src32k.fitPreHistoryAgentsMD + src32k.fitVolatileTailBase + src32k.fitTurnStatePending + accFitHist
					prevRep = plan.inputs.ScriptedStandingDriverTokens + ps.volatileTailTokens + accHistCap + oaiEx
				}
				if expectedFirstCut <= 2 || plan.firstAuthorizedCutStep != expectedFirstCut {
					t.Fatalf("implementation_long/32k_auto first_authorized_cut_step = %d, want scripted overflow step %d (>2)",
						plan.firstAuthorizedCutStep, expectedFirstCut)
				}
				if plan.authorizedCutCount <= 0 || plan.authorizedCutCount >= plan.inputs.ExpectedCoordCalls/2 {
					t.Fatalf("implementation_long/32k_auto authorized_cut_count = %d, want bounded positive count < %d",
						plan.authorizedCutCount, plan.inputs.ExpectedCoordCalls/2)
				}

				preCutStep := max(3, plan.firstAuthorizedCutStep/2)
				// Build a clean pre-cut prefix slice (session_title + coord steps 1..preCutStep)
				// and evaluate through the exact same oracle pipeline.
				subPlan := pc11ScriptedWorkloadPlan{
					inputs:                 plan.inputs,
					authorizedCutCount:     plan.authorizedCutCount,
					firstAuthorizedCutStep: plan.firstAuthorizedCutStep,
					steps:                  append([]pc11ScriptedStepSpec(nil), plan.steps[:preCutStep+1]...),
				}
				turnFn := pc11PlanCoordTurnTokenLookup(subPlan)
				standingTok := max(pc11SyntheticStandingTokens, ((plan.steps[1].minStableStandingTokens+127)/128)*128)
				base := makeSyntheticCoordinatorReceipt(t, "implementation_long", preCutStep, preCutStep, true, win32k, routeKind, standingTok, turnFn, pc11SyntheticMutator{})
				mutated := makeSyntheticCoordinatorReceipt(t, "implementation_long", preCutStep, preCutStep, true, win32k, routeKind, standingTok, turnFn, pc11SyntheticMutator{
					mutateHistory: func(step int, h []string) []string {
						if step == preCutStep && len(h) > 0 {
							const marker = "unauthorized-pre-cut-rewrite-"
							if len(h[0]) > len(marker) {
								h[0] = marker + h[0][len(marker):]
							} else {
								h[0] = marker
							}
						}
						return h
					},
				})
				evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
					rep := PC11ReferenceCeilingCellReport{
						CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: win32k.ID,
						Route: routeKind, Model: modelID, Violations: make([]PC11ReferenceCeilingViolation, 0),
					}
					aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, modelID)
					refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
					state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
					oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
					populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
					rep.Passed = len(rep.Violations) == 0
					return rep
				}
				baseRep := evalSlice(base)
				if !baseRep.Passed || len(baseRep.Violations) != 0 {
					t.Fatalf("clean 32k_auto pre-cut control must pass with 0 violations, got: %+v", baseRep.Violations)
				}
				mutRep := evalSlice(mutated)
				assertFixedPC11Allowed(t, baseRep.Allowed, mutRep.Allowed)
				if mutRep.Passed {
					t.Fatalf("expected pre-cut history rewrite at step %d (< first_cut=%d) to fail", preCutStep, plan.firstAuthorizedCutStep)
				}
				if !hasPC11Violation(mutRep.Violations, "I12", "missing_tier_hit", preCutStep) {
					t.Fatalf("expected I12/missing_tier_hit for pre-cut history rewrite at step %d (< first_cut=%d), got %+v",
						preCutStep, plan.firstAuthorizedCutStep, mutRep.Violations)
				}
			})
		}
	})

	t.Run("worker_fanout_causal_ordering", func(t *testing.T) {
		valid := []PairedCapturedExchange{
			{Producer: string(modelcall.ProducerSessionTitle), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_a"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_b"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_c"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_a"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_b"},
			{Producer: string(modelcall.ProducerWorker), SessionID: "worker_c"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
			{Producer: string(modelcall.ProducerCoordinator), SessionID: "coord"},
		}
		if vs := validatePC11WorkloadOrdering("worker_fanout", valid); len(vs) != 0 {
			t.Fatalf("valid parked-then-woken worker_fanout schedule failed causal ordering: %+v", vs)
		}

		earlyWorker := append([]PairedCapturedExchange(nil), valid...)
		earlyWorker[1], earlyWorker[4] = earlyWorker[4], earlyWorker[1]
		if vs := validatePC11WorkloadOrdering("worker_fanout", earlyWorker); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when worker precedes coord 2 dispatch, got %+v", vs)
		}

		earlyWake := append([]PairedCapturedExchange(nil), valid...)
		earlyWake[9], earlyWake[10] = earlyWake[10], earlyWake[9]
		if vs := validatePC11WorkloadOrdering("worker_fanout", earlyWake); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when coord 4 wake precedes worker completion, got %+v", vs)
		}

		missingTurn := append([]PairedCapturedExchange(nil), valid[:11]...)
		if vs := validatePC11WorkloadOrdering("worker_fanout", missingTurn); !hasPC11Violation(vs, "I18", "producer_order_violated", 0) {
			t.Fatalf("expected I18/producer_order_violated when coord 5 closeout is missing, got %+v", vs)
		}
	})

	t.Run("restart_mid_session_standing_drift_and_history_rewrite", func(t *testing.T) {
		manRestart, manErr := lookupAllowanceManifest(manifests, "restart_mid_session", "131k_auto")
		testutil.FailErr(t, "lookupAllowanceManifest restart_mid_session/131k_auto", manErr)
		for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
			t.Run(routeKind, func(t *testing.T) {
				modelID := "claude-sonnet-4-6"
				if routeKind == "automatic_prefix" {
					modelID = "gpt-5.4"
				}
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					"restart_mid_session", winSpec, routeKind, modelID, cfg, manRestart, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest restart_mid_session", planErr)

				sliceSteps := 6
				if plan.firstAuthorizedCutStep > 0 && plan.firstAuthorizedCutStep <= sliceSteps {
					sliceSteps = max(3, plan.firstAuthorizedCutStep-1)
				}
				subPlan := pc11ScriptedWorkloadPlan{
					inputs:                 plan.inputs,
					authorizedCutCount:     plan.authorizedCutCount,
					firstAuthorizedCutStep: plan.firstAuthorizedCutStep,
					steps:                  append([]pc11ScriptedStepSpec(nil), plan.steps[:sliceSteps+1]...),
				}
				turnFn := pc11PlanCoordTurnTokenLookup(subPlan)
				standingTok := max(pc11SyntheticStandingTokens, ((plan.steps[1].minStableStandingTokens+127)/128)*128)
				evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
					rep := PC11ReferenceCeilingCellReport{
						CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: winSpec.ID,
						Route: routeKind, Model: modelID, Violations: make([]PC11ReferenceCeilingViolation, 0),
					}
					aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, modelID)
					refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
					state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
					oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
					populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
					rep.Passed = len(rep.Violations) == 0
					return rep
				}

				base := makeSyntheticCoordinatorReceipt(t, "restart_mid_session", sliceSteps, sliceSteps, true, winSpec, routeKind, standingTok, turnFn, pc11SyntheticMutator{})
				baseRep := evalSlice(base)
				if !baseRep.Passed || len(baseRep.Violations) != 0 {
					t.Fatalf("clean restart_mid_session control must pass, got: %+v", baseRep.Violations)
				}

				standingDrift := makeSyntheticCoordinatorReceipt(t, "restart_mid_session", sliceSteps, sliceSteps, true, winSpec, routeKind, standingTok, turnFn, pc11SyntheticMutator{
					mutateStanding: func(step int, s string) string {
						if step == sliceSteps {
							return "RESTART-STANDING-DRIFT-" + s[len("RESTART-STANDING-DRIFT-"):]
						}
						return s
					},
				})
				driftRep := evalSlice(standingDrift)
				assertFixedPC11Allowed(t, baseRep.Allowed, driftRep.Allowed)
				if driftRep.Passed || !hasPC11Violation(driftRep.Violations, "I12", "missing_tier_hit", sliceSteps) || !hasPC11Violation(driftRep.Violations, "I10", "step_cost_exceeded", sliceSteps) {
					t.Fatalf("expected restart_mid_session standing drift to fail with I12/missing_tier_hit and I10/step_cost_exceeded at step %d, got passed=%v viols=%+v",
						sliceSteps, driftRep.Passed, driftRep.Violations)
				}
			})
		}
	})

	t.Run("worker_fanout_volatile_tail_bloat_rejected", func(t *testing.T) {
		manFanout, manErr := lookupAllowanceManifest(manifests, "worker_fanout", "131k_auto")
		testutil.FailErr(t, "lookupAllowanceManifest worker_fanout/131k_auto", manErr)
		for _, routeKind := range []string{"direct_claude", "automatic_prefix"} {
			t.Run(routeKind, func(t *testing.T) {
				modelID := "claude-sonnet-4-6"
				if routeKind == "automatic_prefix" {
					modelID = "gpt-5.4"
				}
				profile := resolvePairedReplayProfile(routeKind, modelID, sched)
				plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
					"worker_fanout", winSpec, routeKind, modelID, cfg, manFanout, profile, sched, counter,
				)
				testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest worker_fanout", planErr)

				// Coordinator-only slice (session_title + coord steps 1..3) verifying
				// uncached volatile-tail bloat on worker_fanout is rejected without
				// moving the allowed ceiling.
				var coordOnlySteps []pc11ScriptedStepSpec
				for _, s := range plan.steps {
					if s.producer == modelcall.ProducerSessionTitle || (s.producer == modelcall.ProducerCoordinator && s.occurrenceIndex <= 3) {
						coordOnlySteps = append(coordOnlySteps, s)
					}
				}
				subPlan := pc11ScriptedWorkloadPlan{
					inputs: plan.inputs,
					steps:  coordOnlySteps,
				}
				turnFn := pc11PlanCoordTurnTokenLookup(subPlan)
				standingTok := max(pc11SyntheticStandingTokens, ((coordOnlySteps[1].minStableStandingTokens+127)/128)*128)
				evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
					rep := PC11ReferenceCeilingCellReport{
						CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: winSpec.ID,
						Route: routeKind, Model: modelID, Violations: make([]PC11ReferenceCeilingViolation, 0),
					}
					aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, modelID)
					refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
					state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
					oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
					populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
					rep.Passed = len(rep.Violations) == 0
					return rep
				}

				base := makeSyntheticCoordinatorReceipt(t, "worker_fanout", 3, 3, true, winSpec, routeKind, standingTok, turnFn, pc11SyntheticMutator{})
				baseRep := evalSlice(base)
				if !baseRep.Passed || len(baseRep.Violations) != 0 {
					t.Fatalf("clean worker_fanout control must pass, got: %+v", baseRep.Violations)
				}

				mut := makeSyntheticCoordinatorReceipt(t, "worker_fanout", 3, 3, true, winSpec, routeKind, standingTok, turnFn, pc11SyntheticMutator{
					extraTail: func(step int) string {
						if step == 3 {
							return strings.Repeat("fanout-tail-bloat-", 6000)
						}
						return ""
					},
				})
				mutRep := evalSlice(mut)
				assertFixedPC11Allowed(t, baseRep.Allowed, mutRep.Allowed)
				if mutRep.Passed || !hasPC11Violation(mutRep.Violations, "I10", "uncached_surplus", 3) {
					t.Fatalf("expected worker_fanout volatile tail bloat at step 3 to fail with I10/uncached_surplus, got passed=%v viols=%+v",
						mutRep.Passed, mutRep.Violations)
				}
			})
		}
	})

	t.Run("off_by_one_restart_and_reordered_write_rejected_with_equal_aggregates", func(t *testing.T) {
		win1M := host48WindowSpec{ID: "1m_explicit", WindowTokens: 1048576, WindowSource: compaction.WindowSourceExplicit}
		profile := resolvePairedReplayProfile("direct_claude", "claude-sonnet-4-6", sched)

		// 1. Off-by-one restart: swap step 150 (mod read) and step 151 (Boot 2
		// restart turn) payloads on restart_mid_session/1m_explicit. Aggregate
		// history tokens across steps 1..152 are identical, yet the step-level
		// ceiling rejects the oversized payload arriving at step 151.
		t.Run("off_by_one_restart_step", func(t *testing.T) {
			manRestart, manErr := lookupAllowanceManifest(manifests, "restart_mid_session", "1m_explicit")
			testutil.FailErr(t, "lookupAllowanceManifest restart_mid_session/1m_explicit", manErr)
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
				"restart_mid_session", win1M, "direct_claude", "claude-sonnet-4-6", cfg, manRestart, profile, sched, counter,
			)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest restart_mid_session", planErr)

			const sliceSteps = 152
			subPlan := pc11ScriptedWorkloadPlan{
				inputs: plan.inputs,
				steps:  append([]pc11ScriptedStepSpec(nil), plan.steps[:sliceSteps+1]...),
			}
			baseLookup := pc11PlanCoordTurnTokenLookup(subPlan)
			tok150 := baseLookup(150)
			tok151 := baseLookup(151)
			if tok150 <= tok151 {
				t.Fatalf("precondition failed: expected restart_mid_session step 150 read (%d) > step 151 Boot 2 (%d)", tok150, tok151)
			}
			swappedLookup := func(step int) int {
				switch step {
				case 150:
					return tok151
				case 151:
					return tok150
				default:
					return baseLookup(step)
				}
			}
			standingTok := max(pc11SyntheticStandingTokens, ((plan.steps[1].minStableStandingTokens+127)/128)*128)
			evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
				rep := PC11ReferenceCeilingCellReport{
					CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: win1M.ID,
					Route: "direct_claude", Model: "claude-sonnet-4-6", Violations: make([]PC11ReferenceCeilingViolation, 0),
				}
				aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, "claude-sonnet-4-6")
				refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
				state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
				oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
				populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
				rep.Passed = len(rep.Violations) == 0
				return rep
			}

			base := makeSyntheticCoordinatorReceipt(t, "restart_mid_session", sliceSteps, sliceSteps, true, win1M, "direct_claude", standingTok, baseLookup, pc11SyntheticMutator{})
			baseRep := evalSlice(base)
			if !baseRep.Passed || len(baseRep.Violations) != 0 {
				t.Fatalf("clean restart_mid_session 1..152 control must pass, got: %+v", baseRep.Violations)
			}

			offByOne := makeSyntheticCoordinatorReceipt(t, "restart_mid_session", sliceSteps, sliceSteps, true, win1M, "direct_claude", standingTok, swappedLookup, pc11SyntheticMutator{})
			mutRep := evalSlice(offByOne)
			assertFixedPC11Allowed(t, baseRep.Allowed, mutRep.Allowed)
			if mutRep.Passed || !hasPC11Violation(mutRep.Violations, "I10", "write_ttl_exceeded", 151) {
				t.Fatalf("expected off-by-one restart (step 150/151 swap with equal aggregates) to fail with I10/write_ttl_exceeded at step 151, got passed=%v viols=%+v",
					mutRep.Passed, mutRep.Violations)
			}
		})

		// 2. Reordered write: swap step 296 (mod read) and step 297 (writeImpl)
		// payloads on implementation_long/1m_explicit. Aggregate history tokens
		// across the entire 300-step workload are identical, yet the step-level
		// ceiling rejects the oversized payload arriving at the write step.
		t.Run("reordered_write_step", func(t *testing.T) {
			manImpl, manErr := lookupAllowanceManifest(manifests, "implementation_long", "1m_explicit")
			testutil.FailErr(t, "lookupAllowanceManifest implementation_long/1m_explicit", manErr)
			plan, planErr := buildPC11ScriptedWorkloadPlanFromManifest(
				"implementation_long", win1M, "direct_claude", "claude-sonnet-4-6", cfg, manImpl, profile, sched, counter,
			)
			testutil.FailErr(t, "buildPC11ScriptedWorkloadPlanFromManifest implementation_long", planErr)

			const sliceSteps = 298
			subPlan := pc11ScriptedWorkloadPlan{
				inputs: plan.inputs,
				steps:  append([]pc11ScriptedStepSpec(nil), plan.steps[:sliceSteps+1]...),
			}
			baseLookup := pc11PlanCoordTurnTokenLookup(subPlan)
			tok296 := baseLookup(296)
			tok297 := baseLookup(297)
			if tok296 <= tok297 {
				t.Fatalf("precondition failed: expected implementation_long step 296 read (%d) > step 297 write (%d)", tok296, tok297)
			}
			swappedLookup := func(step int) int {
				switch step {
				case 296:
					return tok297
				case 297:
					return tok296
				default:
					return baseLookup(step)
				}
			}
			standingTok := max(pc11SyntheticStandingTokens, ((plan.steps[1].minStableStandingTokens+127)/128)*128)
			evalSlice := func(rec PairedCaptureReceipt) PC11ReferenceCeilingCellReport {
				rep := PC11ReferenceCeilingCellReport{
					CellID: rec.Summary.CellID, Workload: rec.Summary.Workload, WindowMode: win1M.ID,
					Route: "direct_claude", Model: "claude-sonnet-4-6", Violations: make([]PC11ReferenceCeilingViolation, 0),
				}
				aligned := alignPC11PlanToCapturedExchanges(subPlan, rec.Exchanges, "claude-sonnet-4-6")
				refSteps, tierBoundsByLID := buildPC11ReferenceStepsFromPlan(subPlan, aligned, profile, sched)
				state := replayPC11CandidateToOracle(&rep, rec, profile, counter, refSteps, tierBoundsByLID)
				oracleRep := EvaluateWorkloadCost(rep.CellID, refSteps, state.candObs)
				populatePC11ReportFromOracle(&rep, oracleRep, state, subPlan)
				rep.Passed = len(rep.Violations) == 0
				return rep
			}

			base := makeSyntheticCoordinatorReceipt(t, "implementation_long", sliceSteps, sliceSteps, true, win1M, "direct_claude", standingTok, baseLookup, pc11SyntheticMutator{})
			baseRep := evalSlice(base)
			if !baseRep.Passed || len(baseRep.Violations) != 0 {
				t.Fatalf("clean implementation_long 1..298 control must pass, got: %+v", baseRep.Violations)
			}

			reordered := makeSyntheticCoordinatorReceipt(t, "implementation_long", sliceSteps, sliceSteps, true, win1M, "direct_claude", standingTok, swappedLookup, pc11SyntheticMutator{})
			mutRep := evalSlice(reordered)
			assertFixedPC11Allowed(t, baseRep.Allowed, mutRep.Allowed)
			if mutRep.Passed || !hasPC11Violation(mutRep.Violations, "I10", "write_ttl_exceeded", 297) {
				t.Fatalf("expected reordered write (step 296/297 swap with equal aggregates) to fail with I10/write_ttl_exceeded at step 297, got passed=%v viols=%+v",
					mutRep.Passed, mutRep.Violations)
			}
		})
	})
}

// TestPC11AuthoritativeWorkloadSpecScheduleConsistency verifies that
// pc11CheckpointLabel and pc11StepTurnStateTokens derive strictly from the
// single authoritative independentWorkloadSpec across all four canonical
// workloads with no duplicated schedules.
func TestPC11AuthoritativeWorkloadSpecScheduleConsistency(t *testing.T) {
	src := pc11ExecutableSourceCounts{
		turnStatePending:        11,
		turnStateFanoutAck:      22,
		turnStateFanoutSynth:    33,
		turnStateDone:           44,
		fitTurnStatePending:     12,
		fitTurnStateFanoutAck:   23,
		fitTurnStateFanoutSynth: 34,
		fitTurnStateDone:        45,
	}
	for _, workload := range host48Workloads {
		spec, ok := independentReplayWorkloadSpec(workload)
		if !ok {
			t.Fatalf("missing authoritative spec for workload %q", workload)
		}
		for _, cp := range spec.coordCheckpoints {
			want := fmt.Sprintf("coord_%d", cp)
			if got := pc11CheckpointLabel(workload, string(modelcall.ProducerCoordinator), cp, 0); got != want {
				t.Fatalf("%s coord checkpoint %d = %q, want %q", workload, cp, got, want)
			}
		}
		if spec.workerCompleteCheckpoint > 0 {
			if got := pc11CheckpointLabel(workload, string(modelcall.ProducerWorker), 0, spec.workerCompleteCheckpoint); got != "workers_complete" {
				t.Fatalf("%s worker checkpoint %d = %q, want workers_complete", workload, spec.workerCompleteCheckpoint, got)
			}
		}
		switch workload {
		case "implementation_long":
			w1, _, _ := pc11StepTurnStateTokens(workload, spec.progressUpdateStep, spec.coordCalls, src, src)
			w2, _, _ := pc11StepTurnStateTokens(workload, spec.progressUpdateStep+1, spec.coordCalls, src, src)
			w3, _, _ := pc11StepTurnStateTokens(workload, spec.progressUpdateStep+2, spec.coordCalls, src, src)
			if w1 != src.turnStatePending || w2 != 0 || w3 != src.turnStateDone {
				t.Fatalf("implementation_long turn-state lifecycle = (%d, %d, %d), want (%d, 0, %d)",
					w1, w2, w3, src.turnStatePending, src.turnStateDone)
			}
		case "worker_fanout":
			w3, _, _ := pc11StepTurnStateTokens(workload, spec.fanoutAckStep-1, spec.coordCalls, src, src)
			w4, _, _ := pc11StepTurnStateTokens(workload, spec.fanoutAckStep, spec.coordCalls, src, src)
			w5, _, _ := pc11StepTurnStateTokens(workload, spec.fanoutSynthesisStep, spec.coordCalls, src, src)
			if w3 != src.turnStatePending || w4 != src.turnStateFanoutAck || w5 != src.turnStateFanoutSynth {
				t.Fatalf("worker_fanout turn-state lifecycle = (%d, %d, %d), want (%d, %d, %d)",
					w3, w4, w5, src.turnStatePending, src.turnStateFanoutAck, src.turnStateFanoutSynth)
			}
		default:
			w, f, p := pc11StepTurnStateTokens(workload, 1, spec.coordCalls, src, src)
			if w != 0 || f != 0 || p != 0 {
				t.Fatalf("%s non-progress workload returned non-zero turn state (%d,%d,%d)", workload, w, f, p)
			}
		}
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected host48FirstPrompt to panic on unknown workload")
			}
		}()
		_ = host48FirstPrompt("unknown_workload")
	}()
}

// TestPC11AutomaticPrefixBlockAlignmentTierHits verifies both exact-standing
// block alignment and residue-safe unknown-standing block-crossing guarantees
// on automatic_prefix (just below, at, and above the 128-token block boundary),
// while preserving real warm history miss detection.
func TestPC11AutomaticPrefixBlockAlignmentTierHits(t *testing.T) {
	sched := mustSyntheticTariff(t)
	profile := resolvePairedReplayProfile("automatic_prefix", "gpt-5.4", sched)
	// Unaligned standing: 5000 = 39*128 + 8 (aligned standing = 4992; next block boundary = 5120 at +120 history tokens).
	const standing = 5000
	parsed := &promptcachesim.ParsedRequest{
		Positions: []promptcachesim.WirePosition{
			{Section: promptcachesim.LocationSystem, Tokens: standing},
			{Section: promptcachesim.LocationMessages, Tokens: 512},
		},
		TotalTokens: standing + 512,
	}

	// Residue-safe unknown-standing guarantee: must require historyMin >= blockSize (128)
	// across ALL standing residues (including 128-aligned 4992 where +127 does NOT cross a block).
	if pc11AutomaticHistoryGuaranteesBlockCrossing(4992, 127, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must NOT require history when historyMin=127 < blockSize=128")
	}
	if !pc11AutomaticHistoryGuaranteesBlockCrossing(4992, 128, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must require history when historyMin=128 >= blockSize=128")
	}
	if !pc11AutomaticHistoryGuaranteesBlockCrossing(standing, 128, profile.Bounds.MinEligible, 128) {
		t.Fatal("unknown-residue guarantee must require history for unaligned standing when historyMin=128")
	}

	// 1. Exact standing just below block boundary (+119 history -> 5119 -> aligned 4992 <= 5000).
	if pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 119, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +119 history past unaligned 5000 standing NOT to guarantee a block crossing")
	}
	hitsBelow := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 4992, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 119},
	)
	if !hitsBelow["standing"] || hitsBelow["history"] {
		t.Fatalf("below boundary hits = %+v, want standing=true history=false", hitsBelow)
	}

	// 2. Exact standing at block boundary (+120 history -> 5120 > 5000).
	if !pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 120, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +120 history past unaligned 5000 standing to guarantee a block crossing at 5120")
	}
	hitsAt := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 120},
	)
	if !hitsAt["standing"] || !hitsAt["history"] {
		t.Fatalf("at boundary hits = %+v, want standing=true history=true", hitsAt)
	}
	// Real warm history miss at exact boundary (read stops at 4992 <= 5000).
	missAt := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 4992, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 120},
	)
	if !missAt["standing"] || missAt["history"] {
		t.Fatalf("real miss at boundary hits = %+v, want standing=true history=false", missAt)
	}

	// 3. Exact standing above block boundary (+256 history -> 5256 -> aligned 5248 > 5000).
	if !pc11AutomaticHistoryGuaranteesBlockCrossingExact(standing, 256, profile.Bounds.MinEligible, 128) {
		t.Fatal("expected +256 history past unaligned 5000 standing to guarantee a block crossing at 5248")
	}
	hitsAbove := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5248, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 256},
	)
	if !hitsAbove["standing"] || !hitsAbove["history"] {
		t.Fatalf("above boundary hits = %+v, want standing=true history=true", hitsAbove)
	}
	partialAbove := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 256},
	)
	if !partialAbove["standing"] || partialAbove["history"] {
		t.Fatalf("partial history read above boundary = %+v, want standing=true history=false", partialAbove)
	}

	// 4. Actual read past standing when minHistoryNeed didn't cross a block must NOT be disqualified.
	actualPastStanding := extractPC11TierHits(
		[]promptcachesim.IntervalRecord{{StartTokens: 0, EndTokens: 5120, Bin: "read"}},
		parsed, profile, pc11ReferenceTierBounds{minStandingNeed: standing, minHistoryNeed: 64},
	)
	if !actualPastStanding["standing"] || !actualPastStanding["history"] {
		t.Fatalf("actual read past standing = %+v, want standing=true history=true", actualPastStanding)
	}
}

