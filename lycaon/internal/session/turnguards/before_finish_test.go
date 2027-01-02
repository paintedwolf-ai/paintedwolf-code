package turnguards

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBeforeFinish_ProgressUpdatesCannotOverrideWorkerOrPlanObligations(t *testing.T) {
	snap := progress.Snapshot{
		RunID: "run-review",
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Card 1"},
			{ID: "p2", State: progress.ProgressStatePending, Label: "Card 2"},
			{ID: "p3", State: progress.ProgressStatePending, Label: "Card 3"},
			{ID: "p4", State: progress.ProgressStatePending, Label: "Card 4"},
			{ID: "p5", State: progress.ProgressStatePending, Label: "Card 5"},
		},
	}.WithDocumentVersion(4)

	// A parked worker owns continuation even after a progress update.
	state := stubParentState{
		reading: workeroutcomes.ParentReading{
			ProjectID:            "proj-1",
			CoordinatorSessionID: "coord-1",
			Generation:           12,
			Known:                true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: api.WorkerStateIdle, OutcomeStatus: "complete", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w2", Ordinal: 1, JobID: "j2"}, State: api.WorkerStateIdle, OutcomeStatus: "partial", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w7", Ordinal: 1, JobID: "j7"}, State: api.WorkerStateWorking, Reason: workerstate.ReasonParked, Parked: true},
			},
		},
	}
	svc, sess, _ := newEligibilityTestService(t, state, snap)
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Verify all 5 cards."},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}

	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history,
		"Card 1 is verified [cite: bad#1]; cards 2-5 remain pending while w7 is still running.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true,
	)
	if !blocked || reject == nil || reject.Code() != policycode.CoordinatorHostTurnRequiresWait {
		t.Fatalf("parked worker with progress update must block with %s: blocked=%v reject=%v",
			policycode.CoordinatorHostTurnRequiresWait, blocked, reject)
	}

	// After worker settlement, open progress still prevents closeout.
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{
			ProjectID:            "proj-1",
			CoordinatorSessionID: "coord-1",
			Generation:           15,
			Known:                true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: api.WorkerStateIdle, OutcomeStatus: "complete", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w7", Ordinal: 1, JobID: "j7"}, State: api.WorkerStateIdle, OutcomeStatus: "partial", Accounted: true},
			},
		},
	}
	svc2, sess2, _ := newEligibilityTestService(t, idleState, snap)
	reject2, blocked2 := svc2.BeforeFinish(
		t.Context(), sess2, history,
		"Everything is finished! All cards are done.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true,
	)
	if !blocked2 || reject2 == nil || reject2.Code() != policycode.ProgressOpenBeforeCloseout {
		t.Fatalf("all workers idle + 4 pending rows + partial outcomes + turnTools=[update_progress] must block with %s: blocked=%v reject=%v",
			policycode.ProgressOpenBeforeCloseout, blocked2, reject2)
	}
}

func TestBeforeFinish_NoLexicalHeuristicsNonEnglishAndFinishedProse(t *testing.T) {
	snap := progress.Snapshot{
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStatePending, Label: "验证全部模块"},
		},
	}.WithDocumentVersion(1)
	state := stubParentState{reading: workeroutcomes.ParentReading{Known: true}}
	svc, sess, _ := newEligibilityTestService(t, state, snap)

	history := []api.Message{
		{ID: "u-zh", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "请完成所有剩余的验证工作。"},
	}
	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history,
		"Everything is finished and complete! Nothing remains.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"read"}, true,
	)
	if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout {
		t.Fatalf("non-English request with 'everything is finished' prose and typed pending work must block: blocked=%v reject=%v", blocked, reject)
	}
}

func TestBeforeFinish_UnknownWorkerReadNeverCertifiesSettlement(t *testing.T) {
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
	}.WithDocumentVersion(1)
	state := stubParentState{
		err: &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, Detail: "sqlite busy"},
	}
	svc, sess, _ := newEligibilityTestService(t, state, snap)
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Summarize."},
	}

	disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusUnknown || disp.AllowsOrdinaryCompletion() {
		t.Fatalf("unknown worker read must not allow ordinary completion: %+v", disp)
	}
	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history, "All done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, true,
	)
	if !blocked || reject == nil {
		t.Fatalf("unknown worker read must block settlement, got blocked=%v reject=%v", blocked, reject)
	}
	forcedReject, forcedBlocked := svc.BeforeFinish(
		t.Context(), sess, history, "All done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, false,
	)
	if !forcedBlocked || forcedReject == nil || !errors.Is(forcedReject, guidance.ErrCloseoutStopped) {
		t.Fatalf("unknown worker read on forced closeout must stop, got blocked=%v reject=%v", forcedBlocked, forcedReject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion on unknown worker read = %v, want ErrCloseoutStopped", err)
	}
}

func TestBeforeFinish_SideReplyDuringRunningReviewAndAskMode(t *testing.T) {
	activeState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j1"}, State: api.WorkerStateWorking},
			},
		},
	}
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Background review"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, activeState, snap)

	directHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Start background review"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "What is currently running?"},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, directHistory, "implement_investigate", nil)
	if disp == nil || !disp.IsSideReply() {
		t.Fatalf("expected side_reply disposition for direct user question during running review, got %+v", disp)
	}
	if reject, blocked := svc.BeforeFinish(
		t.Context(), sess, directHistory, "Worker w1 is currently reviewing the auth package.", guidance.CloseoutDraft{}, "implement_investigate", false, nil, true,
	); blocked || reject != nil {
		t.Fatalf("side reply during running review must remain visible: blocked=%v reject=%v", blocked, reject)
	}

	askSess := *sess
	askSess.Mode = api.SessionModeAsk
	if reject, blocked := svc.BeforeFinish(
		t.Context(), &askSess, directHistory, "Here is the explanation.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, true,
	); blocked || reject != nil {
		t.Fatalf("Ask mode must not be blocked: blocked=%v reject=%v", blocked, reject)
	}
}

func TestBeforeFinish_HostTurnExhaustionStopsAfterTwoDecisions(t *testing.T) {
	state := stubParentState{
		reading: workeroutcomes.ParentReading{
			CoordinatorSessionID: "coord-1",
			Known:                true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: api.WorkerStateWorking, Parked: true},
			},
		},
	}
	svc, sess, _ := newEligibilityTestService(t, state, progress.Snapshot{})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Audit"},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}
	for i := 0; i < 2; i++ {
		reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Waiting prose", guidance.CloseoutDraft{}, "implement_investigate", false, []string{"read"}, true)
		if !blocked || reject == nil || reject.Code() != policycode.CoordinatorHostTurnRequiresWait || errors.Is(reject, guidance.ErrCloseoutStopped) {
			t.Fatalf("attempt %d: want normal corrective %s, got blocked=%v reject=%v", i+1, policycode.CoordinatorHostTurnRequiresWait, blocked, reject)
		}
	}
	reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Waiting prose again", guidance.CloseoutDraft{}, "implement_investigate", false, []string{"read"}, true)
	if !blocked || reject == nil || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("3rd unchanged attempt must stop with ErrCloseoutStopped, got blocked=%v reject=%v", blocked, reject)
	}
}

type failingProgress struct {
	snap progress.Snapshot
	err  error
}

func (f *failingProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	if f.err != nil {
		return progress.Snapshot{}, f.err
	}
	return f.snap, nil
}

func TestBeforeFinish_UnknownProgressReadBlocksNormalAndForcedThenRecovers(t *testing.T) {
	fp := &failingProgress{err: errors.New("progress db unavailable")}
	state := stubParentState{reading: workeroutcomes.ParentReading{Known: true}, progress: fp}
	svc, sess, _ := newEligibilityTestService(t, state, progress.Snapshot{})
	svc.SetProgress(fp)

	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Finish task."},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusUnknown || disp.BlockReason != string(workeroutcomes.EligibilityBlockUnknownProgressRead) {
		t.Fatalf("expected unknown progress read disposition, got %+v", disp)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, true); !blocked || reject == nil {
		t.Fatalf("normal closeout with unknown progress read must block: blocked=%v reject=%v", blocked, reject)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, false); !blocked || reject == nil || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("forced closeout with unknown progress read must stop: blocked=%v reject=%v", blocked, reject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion with unknown progress read = %v, want ErrCloseoutStopped", err)
	}

	fp.err = nil
	fp.snap = progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
	}.WithDocumentVersion(1)
	dispAfter := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if dispAfter == nil || dispAfter.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("expected eligible after progress read recovers, got %+v", dispAfter)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Done.", guidance.ParseCloseoutDraft("Done.", citationmd.Options{}), "implement_investigate", true, nil, true); blocked || reject != nil {
		t.Fatalf("expected normal closeout allowed after recovery: blocked=%v reject=%v", blocked, reject)
	}
}

func TestBeforeFinish_SideReplyAfterWorkersSettledAndAdoptionSemantics(t *testing.T) {
	// Delivery and accounting are independent.
	settledState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: api.WorkerStateDelivered, OutcomeStatus: "partial", Unaccounted: true},
			},
		},
	}
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Remaining review"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, settledState, snap)

	sideHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Audit repo"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "What is the current status?"},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "update_progress", Outcome: api.ToolResultOutcomeRejected}},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, sideHistory, "implement_investigate", []string{"update_progress"})
	if disp == nil || !disp.IsSideReply() {
		t.Fatalf("direct user status reply after workers settled (with rejected mutation only) must remain SideReply, got %+v", disp)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, sideHistory, "w1 finished partial; p1 is still pending.", guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true); blocked || reject != nil {
		t.Fatalf("side reply must remain visible without blocking: blocked=%v reject=%v", blocked, reject)
	}

	adoptedHistory := append(append([]api.Message(nil), sideHistory[:2]...),
		api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "update_progress", Outcome: api.ToolResultOutcomeCompleted}},
	)
	dispAdopted := svc.CheckReportEligibility(t.Context(), sess, adoptedHistory, "implement_investigate", []string{"update_progress"})
	if dispAdopted == nil || dispAdopted.IsSideReply() || dispAdopted.Status != promptresult.EligibilityStatusBlocked {
		t.Fatalf("adopted turn with completed update_progress must be gated, got %+v", dispAdopted)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, adoptedHistory, "All finished!", guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true); !blocked || reject == nil {
		t.Fatalf("adopted turn with open work must block: blocked=%v reject=%v", blocked, reject)
	}
}

func TestBeforeFinish_MissingStateReaderFailsClosedAndCannotAuthorizeSettlement(t *testing.T) {
	snap := progress.Snapshot{
		RunID: "run-nil-state",
		Rows:  []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, nil, snap)

	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Finish task."},
		{Role: api.MessageRoleAssistant, Content: "All done."},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusUnknown ||
		disp.BlockReason != string(workeroutcomes.EligibilityBlockUnknownWorkerRead) ||
		disp.AllowsOrdinaryCompletion() {
		t.Fatalf("nil state reader must fail closed as unknown_worker_read, got %+v", disp)
	}

	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history, "All done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, false,
	)
	if !blocked || reject == nil || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("forced BeforeFinish with nil state reader must refuse settlement, got blocked=%v reject=%v", blocked, reject)
	}

	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); err == nil || !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion with nil state reader must refuse settlement, got %v", err)
	}

	// A typed nil worker state cannot certify an idle session.
	var typedNil *workeroutcomes.State
	svcTypedNil, sessTypedNil, _ := newEligibilityTestService(t, typedNil, snap)
	dispTypedNil := svcTypedNil.CheckReportEligibility(t.Context(), sessTypedNil, history, "implement_investigate", nil)
	if dispTypedNil == nil || dispTypedNil.Status != promptresult.EligibilityStatusUnknown ||
		dispTypedNil.BlockReason != string(workeroutcomes.EligibilityBlockUnknownWorkerRead) ||
		dispTypedNil.AllowsOrdinaryCompletion() {
		t.Fatalf("typed-nil *workeroutcomes.State must fail closed as unknown_worker_read, got %+v", dispTypedNil)
	}
	if err := svcTypedNil.AssertCompletion(t.Context(), sessTypedNil, promptresult.CompletionBarrierOrdinary); err == nil || !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion with typed-nil *workeroutcomes.State must refuse settlement, got %v", err)
	}

	// Explicitly disabled worker tracking permits a single progress read.
	countingProg := &countingProgress{snap: snap}
	disabledState := workeroutcomes.NewState(workeroutcomes.StatePorts{Progress: countingProg})
	svcDisabled, sessDisabled, _ := newEligibilityTestService(t, disabledState, snap)
	svcDisabled.SetProgress(countingProg)
	dispDisabled := svcDisabled.CheckReportEligibility(t.Context(), sessDisabled, history, "implement_investigate", nil)
	if dispDisabled == nil || !dispDisabled.AllowsOrdinaryCompletion() {
		t.Fatalf("explicitly worker-disabled *workeroutcomes.State must allow terminal completion, got %+v", dispDisabled)
	}
	if countingProg.reads != 1 {
		t.Fatalf("CheckReportEligibility took %d progress snapshots, want 1", countingProg.reads)
	}
}

type countingProgress struct {
	snap  progress.Snapshot
	reads int
}

func (c *countingProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	c.reads++
	return c.snap, nil
}
