package promptcache

import (
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

type pc11ScriptedStepSpec struct {
	producer                      modelcall.SessionProducerKind
	occurrenceIndex               int // 1-based within producer (or within worker session)
	workerOrdinal                 int // One-based by first appearance. Zero for non-workers.
	streamKey                     string
	checkpoint                    string
	standingWriteCapTokens        int
	minStableStandingTokens       int
	newHistoryCapTokens           int
	newHistoryBindingTokens       int
	newHistoryFitBindingTokens    int
	minStableHistoryPerTurn       int
	volatileTailTokens            int  // Uncached content excluding framing.
	framingAllowanceTokens        int  // Provider envelope overhead.
	authorizedStandingTransition  bool // Permitted change to a warm standing key.
	authorizedCut                 bool
	retainedCapAfterCut           int
	retainedMinAfterCut           int
	expectedLeadingOmissionNotice string // Notice covering omitted rows before the opener.
	stepGap                       time.Duration
}

// The script fixes allowances before the capture supplies identities and send order.
type pc11ScriptedWorkloadPlan struct {
	inputs                 PC11ReferenceDerivationInputs
	authorizedCutCount     int
	firstAuthorizedCutStep int
	authorizedCutSteps     []PC11AuthorizedCutStep
	steps                  []pc11ScriptedStepSpec
}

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
	// Fit uses the configured live ceiling before the output reserve is deducted.
	maxForeground := coordAllow.MaxInputTokensPerSend
	configuredHardCeiling := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.hardCeilingPct / 100
	framingAllowance := max(64, coordAllow.FramingAllowanceTokens)
	hardCeiling := configuredHardCeiling
	// Canonical history bounds rows using the effective live window.
	maxLiveRows := min(messageview.MaxCompactionRows, max(history.UncompactedLimit, manifest.Window.EffectiveLiveBudgetTokens/512))
	targetTokens := manifest.Window.EffectiveLiveBudgetTokens * compPolicy.targetTokensPct / 100
	wsAllocRows, wsAllocTokens := pc11ActiveWorkingSetAlloc(manifest.Window.EffectiveLiveBudgetTokens, hardCeiling, targetTokens)

	src, err := measurePC11ExecutableScriptedSources(workload, winSpec.ID, routeKind, cfg, profile, counter)
	if err != nil {
		return pc11ScriptedWorkloadPlan{}, err
	}
	// Provider usage drives calibration independently of the billing counter.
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
	// The workflow boundary and initial progress row count toward the suffix bound before filtering.
	workflowBoundaryChromeRows := wSpec.workflowBoundaryChromeRows
	wsStart := 0
	heldWorkOrd := 0 // Held working-set cutoff.
	wsStartOrd := 0
	cutCount := 0
	firstCutStep := 0
	var cutSteps []PC11AuthorizedCutStep
	// Both user submissions can stay pinned across a restart.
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
			// A new submission resets in-memory cutoffs and calibration.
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
			// The compaction page reads the current view without advancing the held working set.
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
				// Delivered results expose the progress surface.
				stepStandingMin = min(src.fanoutPhase4Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP4 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP4 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase4Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP4 + provStepTurnState
			case 5:
				// Acknowledgement enables synthesis, which omits the spawn tool.
				stepStandingMin = min(src.fanoutPhase5Min, coordStandingCap)
				stepVolatile = src.volatileTailFanoutP5 + stepTurnState
				fitStepVolatile = src.fitVolatileTailFanoutP5 + fitStepTurnState
				providerStandingDriver = min(providerSrc.fanoutPhase5Driver, maxForeground)
				providerStepVolatile = providerSrc.volatileTailFanoutP5 + provStepTurnState
			default:
			}
		}

		// Each fanout phase selects its own tool surface.
		authorizedStanding := workload == "worker_fanout" && (step == 2 || step == 3 || step == 4 || step == 5)
		// Host fit includes tool framing and uses its own estimator on both routes.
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
		// Background compaction sees the latest persisted rows and prior calibration before foreground fit.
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
			// The replacement size depends on the first eligible unprotected slice.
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
			// Compaction checks the canonical budget before accounting for replacement framing.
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
				// The bridge and continuation precede retained rows in each projection.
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
				// A new view retires earlier omissions and covers the filtered workflow rows.
				workflowBoundaryChromeRows = 0
				heldFitStart = 0
				viewCoveredThroughOrd = coveredThroughOrd
				// Rebuild the working set from pre-publication history before applying the splice.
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
				// The fixture disables utility synthesis, leaving the attempt without a reduction.
				attemptSuppressedOrd = nextSup
			}
		}
		if restartCutoffReset && !authorizedCut {
			// A cold restart must rebuild a compacted cutoff unless this page already published.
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
			// Within a view generation the saved cutoff advances monotonically.
			heldWorkOrd = wsStartOrd
		}
		// Foreground fit can hide rows without changing durable history.
		visTurns, visFitDriver, visProjectedFitDriver, visCap, visMin, visProviderCap, visRows, visOAIToolExtra := pc11VisibleTurns(histTurns, heldFitStart, wsStart, viewCoveredThroughOrd)
		omissionIntervals := pc11DisjointOmissionIntervals(workflowBoundaryChromeRows, histTurns, heldFitStart)
		omissionBindTok, omissionWireTok, omErr := pc11MeasureOmissionNotices(omissionIntervals, counter)
		if omErr != nil {
			return pc11ScriptedWorkloadPlan{}, omErr
		}
		// Fit includes per-message and serialized tool overhead before applying calibration.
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
		// An absent tool-call list still contributes a serialized null.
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
			// Incoming rows already count toward the protected recent tail.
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
			// Protect pinned intent and the summary while checking for progress.
			if droppedCount > 0 {
				heldFitStart = nextHeld
				// Tighter fit makes the omitted exchanges eligible for background compaction.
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
				// The next turn uses the same visible transcript estimate as foreground fit.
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
					// Two triggers can describe one physical cut.
					cutSteps[len(cutSteps)-1].Trigger += "+foreground_fit"
					cutSteps[len(cutSteps)-1].RetainedRows = visRows
				}
			}
		}
		expectedLeadingNotice := ""
		if authorizedCut {
			retCap = visCap + omissionWireTok
			if routeKind == "automatic_prefix" {
				// Count retained tool framing once per cut.
				retCap += visOAIToolExtra
				// The leading omission notice occupies history space without satisfying the standing tier.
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
		// The restart reply and new user submission have distinct pinning rules.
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
		// Calibrate the next call from visible transcript estimates and billed provider usage.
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
			checkpoint:                    pc11CheckpointLabel(workload, modelcall.ProducerCoordinator, step),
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
		turnsPerWorker := wSpec.workerCalls / wSpec.workerJobsCompleted
		for wOrd := 1; wOrd <= wSpec.workerJobsCompleted; wOrd++ {
			for turn := 1; turn <= turnsPerWorker; turn++ {
				wTok := src.occ.workerPromptTurn
				if turn == 2 {
					wTok = src.occ.workerReadTurn
				}
				steps = append(steps, pc11ScriptedStepSpec{
					producer:                modelcall.ProducerWorker,
					occurrenceIndex:         turn,
					workerOrdinal:           wOrd,
					streamKey:               fmt.Sprintf("worker:%d", wOrd),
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

// Match by producer and turn so wire content cannot affect the scripted allowances.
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
	matchedWorkerSends := 0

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
		if prod == modelcall.ProducerWorker {
			// Completion spans sessions. Only matched sends advance the checkpoint.
			matchedWorkerSends++
			ps.checkpoint = pc11CheckpointLabel(plan.inputs.Workload, prod, matchedWorkerSends)
		}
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
