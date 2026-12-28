package workeroutcomes_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvaluateReportEligibility_IndependentBlockersAndPriority(t *testing.T) {
	t.Parallel()
	terminalSnap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "done"}},
	}.WithDocumentVersion(1)

	cases := []struct {
		name       string
		reading    workeroutcomes.ParentReading
		snap       progress.Snapshot
		hostCycle  bool
		mayFinish  bool
		wantStatus promptresult.EligibilityStatus
		wantReason workeroutcomes.ReportEligibilityBlockReason
		wantRemedy string
	}{
		{
			name:       "unknown worker read never certifies settlement",
			reading:    workeroutcomes.ParentReading{Known: false, Unknown: &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed}},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusUnknown,
			wantReason: workeroutcomes.EligibilityBlockUnknownWorkerRead,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name: "pending overlay takes priority over open progress and active work",
			reading: workeroutcomes.ParentReading{
				Known:              true,
				PendingOverlayJobs: []string{"j-ov"},
				Workers:            []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j-ov"}, State: workerstate.Working}},
			},
			snap:       progress.Snapshot{Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending}}},
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockPendingOverlays,
			wantRemedy: "OVERLAY_DISPOSITION_REQUIRED_BEFORE_CLOSEOUT",
		},
		{
			name: "asking decision blocks independently",
			reading: workeroutcomes.ParentReading{
				Known:   true,
				Workers: []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j-ask"}, State: workerstate.Asking, DecisionPending: true}},
			},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockAskingDecisions,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name: "actionable failed prerequisite blocks independently",
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:          workeroutcomes.WorkerRoundKey{WorkerID: "w2", JobID: "j-dep"},
					State:        workerstate.Waiting,
					Prerequisite: workeroutcomes.PrerequisiteState{Held: true, ActionableFailure: true},
				}},
			},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockActionablePrerequisites,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name: "unaccounted result blocks independently",
			reading: workeroutcomes.ParentReading{
				Known:   true,
				Workers: []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j-unacc"}, State: workerstate.Delivered, Unaccounted: true}},
			},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockUnaccountedResults,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name: "older unaccounted job blocks even when latest round is idle and accounted",
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:             workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 2, JobID: "j-round2"},
					State:           workerstate.Idle,
					OutcomeStatus:   "complete",
					Accounted:       true,
					UnaccountedJobs: []string{"j-round1"},
				}},
			},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockUnaccountedResults,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name: "pending terminal delivery blocks independently",
			reading: workeroutcomes.ParentReading{
				Known:               true,
				PendingDeliveryJobs: []string{"j-deliv"},
			},
			snap:       terminalSnap,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockPendingDeliveries,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name:       "non-prose surface on host cycle blocks",
			reading:    workeroutcomes.ParentReading{Known: true},
			snap:       terminalSnap,
			hostCycle:  true,
			mayFinish:  false,
			wantStatus: promptresult.EligibilityStatusBlocked,
			wantReason: workeroutcomes.EligibilityBlockSurfaceRequiresAction,
			wantRemedy: "COORDINATOR_HOST_TURN_REQUIRES_WAIT",
		},
		{
			name:       "settled terminal plan with idle workers is eligible",
			reading:    workeroutcomes.ParentReading{Known: true},
			snap:       terminalSnap,
			hostCycle:  true,
			mayFinish:  true,
			wantStatus: promptresult.EligibilityStatusEligible,
			wantReason: workeroutcomes.EligibilityBlockNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
				Inputs:           tc.reading.EligibilityInputs(1, "run-1", "intent-1"),
				Progress:         tc.snap,
				SurfaceMayFinish: tc.mayFinish,
				HostCycleTurn:    tc.hostCycle,
			})
			if d.Status != tc.wantStatus || d.BlockReason != tc.wantReason || d.RemedyCode != tc.wantRemedy {
				t.Fatalf("got status=%q reason=%q remedy=%q, want status=%q reason=%q remedy=%q",
					d.Status, d.BlockReason, d.RemedyCode, tc.wantStatus, tc.wantReason, tc.wantRemedy)
			}
		})
	}
}

func TestEvaluateReportEligibility_ExemptSideReplyAndPlanFree(t *testing.T) {
	t.Parallel()
	activeReading := workeroutcomes.ParentReading{
		Known:   true,
		Workers: []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j1"}, State: workerstate.Working}},
	}

	// Direct user side reply during running review -> EligibilityStatusSideReply.
	side := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:              activeReading.EligibilityInputs(0, "run-1", "intent-side"),
		SurfaceMayFinish:    true,
		HostCycleTurn:       false,
		DirectUserSideReply: true,
	})
	if side.Status != promptresult.EligibilityStatusSideReply || !side.Eligible {
		t.Fatalf("expected side_reply, got %+v", side)
	}
	if !side.Disposition().IsSideReply() {
		t.Fatal("Disposition().IsSideReply() must be true")
	}

	// Ask mode -> Exempt.
	ask := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:  activeReading.EligibilityInputs(0, "", ""),
		AskMode: true,
	})
	if ask.Status != promptresult.EligibilityStatusExempt || !ask.Eligible {
		t.Fatalf("Ask mode must be exempt, got %+v", ask)
	}

	// Plan-free explanation with acknowledged partial -> Eligible with HasOpenPartialOutcome=true.
	partialReading := workeroutcomes.ParentReading{
		Known:   true,
		Workers: []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j1"}, State: workerstate.Idle, OutcomeStatus: "partial", Accounted: true}},
	}
	planFree := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:           partialReading.EligibilityInputs(0, "", "intent-1"),
		Progress:         progress.Snapshot{},
		SurfaceMayFinish: true,
	})
	if !planFree.Eligible || !planFree.HasOpenPartialOutcome {
		t.Fatalf("acknowledged partial without required plan must preserve plan-free completion and expose gap: %+v", planFree)
	}

	// Scope change with na and optional rows -> Eligible with PlanTerminalWithNA=true.
	naSnap := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "done"},
		{ID: "p2", State: progress.ProgressStateNA, Label: "descoped"},
		{ID: "p3", State: progress.ProgressStateOptional, Label: "optional"},
	}}.WithDocumentVersion(2)
	naDecision := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:           workeroutcomes.ParentReading{Known: true}.EligibilityInputs(2, "run-1", "intent-1"),
		Progress:         naSnap,
		SurfaceMayFinish: true,
	})
	if !naDecision.Eligible || !naDecision.PlanTerminalWithNA {
		t.Fatalf("terminal plan with na/optional must be eligible with PlanTerminalWithNA=true: %+v", naDecision)
	}
}

func TestEvaluateReportEligibility_SubstantiveKeyIgnoresLabelRewrite(t *testing.T) {
	t.Parallel()
	snap1 := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "Step 1"},
		{ID: "p2", State: progress.ProgressStatePending, Label: "Original label"},
	}}.WithDocumentVersion(1)
	snap2 := progress.Snapshot{Rows: []progress.Row{
		{ID: "p1", State: progress.ProgressStateDone, Label: "Step 1"},
		{ID: "p2", State: progress.ProgressStatePending, Label: "Rewritten label"},
	}}.WithDocumentVersion(2)

	reading := workeroutcomes.ParentReading{CoordinatorSessionID: "coord-1", Known: true}
	d1 := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs: reading.EligibilityInputs(1, "run-1", "intent-1"), Progress: snap1, SurfaceMayFinish: true,
	})
	d2 := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs: reading.EligibilityInputs(2, "run-1", "intent-1"), Progress: snap2, SurfaceMayFinish: true,
	})
	if d1.SubstantiveKey != d2.SubstantiveKey {
		t.Fatalf("label rewrite changed SubstantiveKey: %q vs %q", d1.SubstantiveKey, d2.SubstantiveKey)
	}
}

func TestBatchFacts_LatestEffectiveOutcomeSupersedesEarlierPartial(t *testing.T) {
	t.Parallel()
	// Worker child-w1 returns partial in round 1, then complete in round 2.
	partialMeta := batchWorkerSummary("j1", api.WorkerSummaryStatusPartial, workercompletion.WorkerCompletionReport{LegStatus: "partial"})
	partialMeta.ChildSessionID = "child-w1"
	completeMeta := batchWorkerSummary("j2", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: "complete"})
	completeMeta.ChildSessionID = "child-w1"

	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "verify all cards"},
		{Role: api.MessageRoleAssistant, WorkerSummary: partialMeta},
		{Role: api.MessageRoleAssistant, WorkerSummary: completeMeta},
	}
	state := surface.ImplementSessionState{WorkersInFlight: 0, PendingOverlayIDs: []string{}}
	if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
		t.Fatal("earlier partial superseded by later complete round for same worker must not poison OpenRepairSinceUserIntent")
	}
	if !workeroutcomes.BatchReadyForSynthesis(state, history, allTerminalProgress(), false, false) {
		t.Fatal("earlier partial superseded by later complete round must not poison BatchReadyForSynthesis")
	}
}

func TestEvaluateReportEligibility_OutOfRangeProgressVersionFailsClosed(t *testing.T) {
	t.Parallel()
	snap := progress.Snapshot{
		RunID: "run-overflow",
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Done"},
		},
	}.WithDocumentVersion(uint64(math.MaxInt64) + 1)

	reading := workeroutcomes.ParentReading{CoordinatorSessionID: "coord-1", Known: true}
	dec := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:           reading.EligibilityInputs(0, "run-overflow", "intent-1"),
		Progress:         snap,
		SurfaceMayFinish: true,
	})
	if dec.Eligible || dec.Status != promptresult.EligibilityStatusUnknown ||
		dec.BlockReason != workeroutcomes.EligibilityBlockUnknownProgressRead {
		t.Fatalf("out-of-range progress version must fail closed as unknown_progress_read, got %+v", dec)
	}
	if dec.Disposition().AllowsOrdinaryCompletion() {
		t.Fatalf("out-of-range progress disposition must not allow ordinary completion: %+v", dec.Disposition())
	}

	// Negative ProgressVersion in EligibilityInputs must also fail closed.
	negDec := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs:           reading.EligibilityInputs(-1, "run-overflow", "intent-1"),
		Progress:         allTerminalProgress(),
		SurfaceMayFinish: true,
	})
	if negDec.Eligible || negDec.Status != promptresult.EligibilityStatusUnknown ||
		negDec.BlockReason != workeroutcomes.EligibilityBlockUnknownProgressRead {
		t.Fatalf("negative progress version must fail closed as unknown_progress_read, got %+v", negDec)
	}
}

func TestEvaluateReportEligibility_ZeroInputsFailClosed(t *testing.T) {
	t.Parallel()
	dec := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Progress:         allTerminalProgress(),
		SurfaceMayFinish: true,
	})
	if dec.Eligible || dec.Status != promptresult.EligibilityStatusUnknown ||
		dec.BlockReason != workeroutcomes.EligibilityBlockUnknownWorkerRead {
		t.Fatalf("zero-value Inputs must fail closed as unknown_worker_read, got %+v", dec)
	}
}

func TestBatchFacts_AssignmentIdentityAggregation(t *testing.T) {
	t.Parallel()

	t.Run("unidentified_outcomes_stay_distinct", func(t *testing.T) {
		t.Parallel()
		partialMeta := batchWorkerSummary("", api.WorkerSummaryStatusPartial, workercompletion.WorkerCompletionReport{LegStatus: "partial"})
		partialMeta.ChildSessionID = ""
		completeMeta := batchWorkerSummary("", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: "complete"})
		completeMeta.ChildSessionID = ""
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "verify all cards"},
			{Role: api.MessageRoleAssistant, WorkerSummary: partialMeta},
			{Role: api.MessageRoleAssistant, WorkerSummary: completeMeta},
		}
		if !workeroutcomes.OpenRepairSinceUserIntent(history, false) {
			t.Fatal("distinct unidentified partial and complete summaries must not collapse onto the same key")
		}
	})

	t.Run("worker_only_identity_supersedes_and_separates", func(t *testing.T) {
		t.Parallel()
		p1 := batchWorkerSummary("job-a", api.WorkerSummaryStatusPartial, workercompletion.WorkerCompletionReport{LegStatus: "partial"})
		p1.ChildSessionID = ""
		c1 := batchWorkerSummary("job-a", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: "complete"})
		c1.ChildSessionID = ""
		history := []api.Message{
			{Role: api.MessageRoleUser, Content: "verify all cards"},
			{Role: api.MessageRoleAssistant, WorkerSummary: p1},
			{Role: api.MessageRoleAssistant, WorkerSummary: c1},
		}
		if workeroutcomes.OpenRepairSinceUserIntent(history, false) {
			t.Fatal("later complete with same worker-only ID must supersede earlier partial")
		}
		cOther := batchWorkerSummary("job-b", api.WorkerSummaryStatusComplete, workercompletion.WorkerCompletionReport{LegStatus: "complete"})
		cOther.ChildSessionID = ""
		historyDistinct := []api.Message{
			{Role: api.MessageRoleUser, Content: "verify all cards"},
			{Role: api.MessageRoleAssistant, WorkerSummary: p1},
			{Role: api.MessageRoleAssistant, WorkerSummary: cOther},
		}
		if !workeroutcomes.OpenRepairSinceUserIntent(historyDistinct, false) {
			t.Fatal("distinct worker-only IDs must not supersede each other")
		}
	})

	t.Run("malformed_envelope_uses_summary_identity_and_status", func(t *testing.T) {
		t.Parallel()
		malformedPartial := &api.WorkerSummaryMeta{
			WorkerID:       "job-m1",
			ChildSessionID: "child-m",
			Status:         api.WorkerSummaryStatusPartial,
			Envelope:       "not-a-valid-envelope",
		}
		malformedComplete := &api.WorkerSummaryMeta{
			WorkerID:       "job-m2",
			ChildSessionID: "child-m",
			Status:         api.WorkerSummaryStatusComplete,
			Envelope:       "not-a-valid-envelope",
		}
		historyPartial := []api.Message{
			{Role: api.MessageRoleUser, Content: "verify all cards"},
			{Role: api.MessageRoleAssistant, WorkerSummary: malformedPartial},
		}
		if !workeroutcomes.OpenRepairSinceUserIntent(historyPartial, false) {
			t.Fatal("malformed envelope with partial status must still report open repair")
		}
		if workeroutcomes.OpenWorkerEnvelopeSince(historyPartial, 1) {
			t.Fatal("malformed envelope must not be treated as an open resumable envelope")
		}
		historySuperseded := []api.Message{
			{Role: api.MessageRoleUser, Content: "verify all cards"},
			{Role: api.MessageRoleAssistant, WorkerSummary: malformedPartial},
			{Role: api.MessageRoleAssistant, WorkerSummary: malformedComplete},
		}
		if workeroutcomes.OpenRepairSinceUserIntent(historySuperseded, false) {
			t.Fatal("later complete summary with same child ID must supersede earlier malformed partial")
		}
	})
}

func TestSourceVerifyBlockerKeyStaysInternalAcrossSerializationAndStaleCheck(t *testing.T) {
	const syntheticCmd = "go test ./pkg/canary --token=secret-canary"
	const syntheticCwd = "sub/canary-dir"
	baseReq := workeroutcomes.ReportEligibilityRequest{
		Inputs: workeroutcomes.EligibilityInputs{
			CoordinatorSessionID: "coord-1",
			RunID:                "run-1",
			IntentID:             "intent-1",
			WorkerGeneration:     2,
			ProgressVersion:      1,
			Known:                true,
		},
		SurfaceMayFinish:       true,
		SourceVerifyBlocked:    true,
		SourceVerifyBlockerKey: syntheticCmd + "|" + syntheticCwd + "@rev-1/root-1:chk-a1=failed",
	}
	dispA := workeroutcomes.EvaluateReportEligibility(baseReq).Disposition()
	if dispA.Status != promptresult.EligibilityStatusBlockedReport {
		t.Fatalf("status = %s, want %s", dispA.Status, promptresult.EligibilityStatusBlockedReport)
	}
	raw, err := json.Marshal(promptresult.Result{MessageID: "m1", Eligibility: dispA})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	serialized := string(raw)
	for _, forbidden := range []string{syntheticCmd, "secret-canary", syntheticCwd, "chk-a1"} {
		if strings.Contains(serialized, forbidden) || strings.Contains(dispA.SubstantiveKey, forbidden) {
			t.Fatalf("command/check identity %q leaked into serialized eligibility: %s", forbidden, serialized)
		}
	}

	dispUnchanged := workeroutcomes.EvaluateReportEligibility(baseReq).Disposition()
	if dispA.StaleAgainst(dispUnchanged) {
		t.Fatal("unchanged source blocker must not be stale")
	}

	replacedReq := baseReq
	replacedReq.SourceVerifyBlockerKey = "go test ./pkg/other|.|@rev-1/root-1:chk-b1=failed"
	dispReplaced := workeroutcomes.EvaluateReportEligibility(replacedReq).Disposition()
	if !dispA.StaleAgainst(dispReplaced) {
		t.Fatal("replaced source blocker must be stale")
	}

	removedReq := baseReq
	removedReq.SourceVerifyBlocked = false
	removedReq.SourceVerifyBlockerKey = ""
	dispRemoved := workeroutcomes.EvaluateReportEligibility(removedReq).Disposition()
	if !dispA.StaleAgainst(dispRemoved) {
		t.Fatal("removed source blocker must be stale")
	}
}
