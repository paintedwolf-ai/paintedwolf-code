package turnguards

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testdbfixture"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/workflowfacts"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubParentState struct {
	state    surface.ImplementSessionState
	reading  workeroutcomes.ParentReading
	err      error
	progress Progress
}

func (s stubParentState) ForSession(context.Context, *api.Session) surface.ImplementSessionState {
	return s.state
}

func (s stubParentState) ForSessionWithReading(ctx context.Context, sess *api.Session) workeroutcomes.SessionReading {
	sr := workeroutcomes.SessionReading{
		State:     s.state,
		Parent:    s.reading,
		ParentErr: s.err,
	}
	if s.progress != nil && sess != nil {
		sr.Progress, sr.ProgressErr = s.progress.Snapshot(ctx, sess.ID)
	}
	return sr
}

func newEligibilityTestService(t *testing.T, state State, snap progress.Snapshot) (*Service, *api.Session, *closeouts.Service) {
	t.Helper()
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadEffectivePolicy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)

	policy := policyfacts.New(stubProfiles{})
	policy.SetSources(nil, nil, nil, stubFeedback{}, nil)
	policy.SetPipeline(pipeline)

	sess := &api.Session{ID: "coord-1", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	store := stubSessions{sess: sess}
	closeoutSvc := closeouts.New(store)
	prog := &stubProgress{snap: snap}
	if ps, ok := state.(stubParentState); ok && ps.progress == nil {
		ps.progress = prog
		state = ps
	}
	svc := New(store, policy, nil, nil, state, nil, nil, nil, nil, closeoutSvc, nil, nil)
	svc.SetProgress(prog)
	return svc, sess, closeoutSvc
}

func TestBeforeFinish_CanonicalIncidentBlockedEvenWithTurnTools(t *testing.T) {
	snap := progress.Snapshot{
		RunID: "run-incident",
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Card 1"},
			{ID: "p2", State: progress.ProgressStatePending, Label: "Card 2"},
			{ID: "p3", State: progress.ProgressStatePending, Label: "Card 3"},
			{ID: "p4", State: progress.ProgressStatePending, Label: "Card 4"},
			{ID: "p5", State: progress.ProgressStatePending, Label: "Card 5"},
		},
	}.WithDocumentVersion(4)

	// 6 acknowledged (1 complete, 5 partial) + 1 parked worker + 4 pending rows.
	// Crucially, turnTools contains "update_progress" — previously this bypassed
	// COORDINATOR_HOST_TURN_REQUIRES_WAIT via len(turnTools) == 0.
	state := stubParentState{
		reading: workeroutcomes.ParentReading{
			ProjectID:            "proj-1",
			CoordinatorSessionID: "coord-1",
			Generation:           12,
			Known:                true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: workerstate.Idle, OutcomeStatus: "complete", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w2", Ordinal: 1, JobID: "j2"}, State: workerstate.Idle, OutcomeStatus: "partial", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w7", Ordinal: 1, JobID: "j7"}, State: workerstate.Working, Reason: workerstate.ReasonParked, Parked: true},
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
	if !blocked || reject == nil || reject.Code() != guard.CoordinatorHostTurnRequiresWaitCode {
		t.Fatalf("incident with parked worker + turnTools=[update_progress] must block with %s: blocked=%v reject=%v",
			guard.CoordinatorHostTurnRequiresWaitCode, blocked, reject)
	}

	// Now 7th worker finishes partial and is acknowledged; 4 pending rows still remain.
	// Even with turnTools=["update_progress"] and partial worker outcomes, PROGRESS_OPEN_BEFORE_CLOSEOUT must block.
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{
			ProjectID:            "proj-1",
			CoordinatorSessionID: "coord-1",
			Generation:           15,
			Known:                true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: workerstate.Idle, OutcomeStatus: "complete", Accounted: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w7", Ordinal: 1, JobID: "j7"}, State: workerstate.Idle, OutcomeStatus: "partial", Accounted: true},
			},
		},
	}
	svc2, sess2, _ := newEligibilityTestService(t, idleState, snap)
	reject2, blocked2 := svc2.BeforeFinish(
		t.Context(), sess2, history,
		"Everything is finished! All cards are done.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true,
	)
	if !blocked2 || reject2 == nil || reject2.Code() != progressOpenBeforeCloseoutCode {
		t.Fatalf("all workers idle + 4 pending rows + partial outcomes + turnTools=[update_progress] must block with %s: blocked=%v reject=%v",
			progressOpenBeforeCloseoutCode, blocked2, reject2)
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
	// Prose explicitly claims everything is finished while typed pending work remains.
	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history,
		"Everything is finished and complete! Nothing remains.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"read"}, true,
	)
	if !blocked || reject == nil || reject.Code() != progressOpenBeforeCloseoutCode {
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
	// Forced closeout (invokeAllowed=false) must also refuse to certify on unknown worker read.
	forcedReject, forcedBlocked := svc.BeforeFinish(
		t.Context(), sess, history, "All done.", guidance.CloseoutDraft{}, "implement_investigate", true, nil, false,
	)
	if !forcedBlocked || forcedReject == nil || !errors.Is(forcedReject, guidance.ErrCloseoutStopped) {
		t.Fatalf("unknown worker read on forced closeout must stop, got blocked=%v reject=%v", forcedBlocked, forcedReject)
	}
	// AssertCompletion must also fail rather than bypassing idle-only gates.
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion on unknown worker read = %v, want ErrCloseoutStopped", err)
	}
}

func TestBeforeFinish_SideReplyDuringRunningReviewAndAskMode(t *testing.T) {
	activeState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", JobID: "j1"}, State: workerstate.Working},
			},
		},
	}
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Background review"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, activeState, snap)

	// Direct user question during running review with no assignment mutation this turn -> SideReply allowed.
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

	// Ask mode -> exempt even with pending rows.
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
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: workerstate.Working, Parked: true},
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
		if !blocked || reject == nil || reject.Code() != guard.CoordinatorHostTurnRequiresWaitCode || errors.Is(reject, guidance.ErrCloseoutStopped) {
			t.Fatalf("attempt %d: want normal corrective %s, got blocked=%v reject=%v", i+1, guard.CoordinatorHostTurnRequiresWaitCode, blocked, reject)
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
	// Unknown progress read must NOT be treated as plan-free.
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

	// Recovery once progress store becomes readable (terminal plan).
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
	// All workers settled, but open progress and a delivered/unaccounted result remain.
	settledState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: workerstate.Delivered, OutcomeStatus: "partial", Unaccounted: true},
			},
		},
	}
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Remaining review"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, settledState, snap)

	// Separate direct user turn u2 after prior assignment u1, with no completed mutation:
	// allowed as SideReply without settling the assignment.
	sideHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Audit repo"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "What is the current status?"},
		// A rejected mutation attempt does NOT adopt the assignment.
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "update_progress", Outcome: api.ToolResultOutcomeRejected}},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, sideHistory, "implement_investigate", []string{"update_progress"})
	if disp == nil || !disp.IsSideReply() {
		t.Fatalf("direct user status reply after workers settled (with rejected mutation only) must remain SideReply, got %+v", disp)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, sideHistory, "w1 finished partial; p1 is still pending.", guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true); blocked || reject != nil {
		t.Fatalf("side reply must remain visible without blocking: blocked=%v reject=%v", blocked, reject)
	}

	// Once u2 completes an assignment-mutating tool, u2 has adopted the assignment and stays gated!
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

func TestCheckReportEligibility_OutOfRangeProgressVersionFailsClosed(t *testing.T) {
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{Known: true, Generation: 3},
	}
	overflowSnap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Done"}},
	}.WithDocumentVersion(uint64(math.MaxInt64) + 1)

	svc, sess, _ := newEligibilityTestService(t, idleState, overflowSnap)
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Finish task."},
	}
	disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusUnknown ||
		disp.BlockReason != string(workeroutcomes.EligibilityBlockUnknownProgressRead) {
		t.Fatalf("out-of-range progress version must fail closed as unknown_progress_read, got %+v", disp)
	}
	if disp.AllowsOrdinaryCompletion() {
		t.Fatalf("out-of-range progress disposition must not allow ordinary completion: %+v", disp)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Done.", guidance.ParseCloseoutDraft("Done.", citationmd.Options{}), "implement_investigate", true, nil, true); !blocked || reject == nil {
		t.Fatalf("BeforeFinish with out-of-range progress version must block: blocked=%v reject=%v", blocked, reject)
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

	// A typed-nil *workeroutcomes.State must also fail closed rather than
	// silently returning Known=true.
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

	// Contrast: an explicitly worker-disabled non-nil *workeroutcomes.State
	// with a single shared progress reader reads progress once and authorizes
	// settlement on a terminal plan.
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

type stubReportPhasePolicy struct {
	WorkflowPolicy
	state         workflowfacts.WorkflowPhaseGuardState
	closeoutGate  workflowfacts.WorkflowCloseoutGateState
	completionErr error
}

func (s stubReportPhasePolicy) ActivePhaseGuardState(context.Context, string) workflowfacts.WorkflowPhaseGuardState {
	return s.state
}

func (s stubReportPhasePolicy) ActiveCloseoutGateState(context.Context, string) (workflowfacts.WorkflowCloseoutGateState, error) {
	return s.closeoutGate, nil
}

func (s stubReportPhasePolicy) AssertSessionCompletion(context.Context, string) error {
	return s.completionErr
}

func TestCheckReportEligibility_AssignmentAdoptionUsesStructuredFacts(t *testing.T) {
	settledState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: workerstate.Delivered, OutcomeStatus: "partial", Unaccounted: true},
			},
		},
	}
	snap := progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Remaining work"}},
	}.WithDocumentVersion(1)
	svc, sess, _ := newEligibilityTestService(t, settledState, snap)
	baseHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Audit repo"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Quick question?"},
	}

	cases := []struct {
		name          string
		extra         []api.Message
		turnTools     []string
		wantSideReply bool
	}{
		{
			name:          "pure prose direct user turn stays side reply",
			wantSideReply: true,
		},
		{
			name: "read-only native tool stays side reply",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", ToolCallID: "c1", Outcome: api.ToolResultOutcomeCompleted}},
			},
			turnTools:     []string{"read"},
			wantSideReply: true,
		},
		{
			name: "refused mutating tool stays side reply",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "replace_lines"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "replace_lines", ToolCallID: "c2", Outcome: api.ToolResultOutcomeRejected}},
			},
			turnTools:     []string{"replace_lines"},
			wantSideReply: true,
		},
		{
			name: "equivalent mutating contract tool adopts assignment",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c3", Name: "replace_lines"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "replace_lines", ToolCallID: "c3", Outcome: api.ToolResultOutcomeCompleted}},
			},
			turnTools:     []string{"replace_lines"},
			wantSideReply: false,
		},
		{
			name: "structured dispatch fact adopts assignment",
			extra: []api.Message{
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", Outcome: api.ToolResultOutcomeCompleted, Dispatch: &api.WorkerDispatch{WorkerID: "w2"}}},
			},
			wantSideReply: false,
		},
		{
			name: "partial file edits on failed tool call adopt assignment",
			extra: []api.Message{
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
					Tool:      "edit",
					Outcome:   api.ToolResultOutcomeFailed,
					FileEdits: []api.FileEditSnapshot{{Path: "main.go"}},
				}},
			},
			wantSideReply: false,
		},
		{
			name:          "claimed turnTools with absent tool results fails closed",
			turnTools:     []string{"read"},
			wantSideReply: false,
		},
		{
			name: "assistant tool call missing settled result fails closed",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c-missing", Name: "read"}}},
			},
			wantSideReply: false,
		},
		{
			name: "unknown completed tool fails closed",
			extra: []api.Message{
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "custom_unverified_tool", Outcome: api.ToolResultOutcomeCompleted}},
			},
			wantSideReply: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := append(append([]api.Message(nil), baseHistory...), tc.extra...)
			disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", tc.turnTools)
			if disp == nil || disp.IsSideReply() != tc.wantSideReply {
				t.Fatalf("IsSideReply() = %v (disp=%+v), want %v", disp != nil && disp.IsSideReply(), disp, tc.wantSideReply)
			}
		})
	}
}

func TestCheckReportEligibility_BlockedVerificationProgressRows(t *testing.T) {
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{Known: true, Generation: 1},
	}
	failedRow := progress.Row{
		ID:    "p2",
		State: progress.ProgressStatePending,
		Label: "Run full verification gate",
		Verification: &progress.VerificationRecord{
			Objective: progress.VerificationObjective{
				ItemID:    "p2",
				SessionID: "coord-1",
				TurnID:    "u1",
				Artifact: progress.VerificationArtifact{
					Kind:     "source_tree",
					Identity: "digest-current",
					Version:  "rev-current",
				},
			},
			Decision: progress.VerificationDecision{
				ReceiptID: "rcpt-full-fail-1",
				Status:    "failed",
			},
		},
	}
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Run full gate"},
	}
	blockedDraft := guidance.CloseoutDraft{
		Answer:       "Full gate failed.",
		Verification: &verification.Assessment{Method: verification.Blocked, Reason: "Full gate exited 255"},
	}
	ordinaryDraft := guidance.CloseoutDraft{Answer: "All done."}
	successDraft := guidance.CloseoutDraft{
		Answer:       "All tests passed.",
		Verification: &verification.Assessment{Method: verification.Project, Reason: "go test ./... passed"},
	}
	invalidBlockedDraft := guidance.CloseoutDraft{
		Answer:       "Full gate failed.",
		Verification: &verification.Assessment{Method: verification.Blocked},
	}

	db := testdbfixture.Open(t)
	rec := invocation.NewSQLRecorder(db).VerificationBindings()
	_, err := rec.RecordVerificationSettlement(t.Context(), invocation.VerificationSettlement{
		ProgramID:            "prog-full-fail-1",
		TerminalOccurrenceID: "occ-full-fail-1",
		SessionID:            "coord-1",
		RootSessionID:        "coord-1",
		TurnID:               "u1",
		ObjectiveID:          "p2",
		ToolCallID:           "call-full-fail-1",
		ChildReceiptID:       "rcpt-full-fail-1",
		RunDisposition:       "exact",
		ExecutionState:       "executed",
		ObservedVerdict:      "failed",
		ObjectiveDecision:    "failed",
		SourceRevision:       "rev-current",
		SourceRootDigest:     "digest-current",
	})
	testutil.FailErr(t, "record failed verification settlement", err)

	currentRev, currentDigest := "rev-current", "digest-current"
	verifSvc := sessionverification.New(nil, nil, nil, nil)
	verifSvc.SetSettlementReader(rec)
	verifSvc.SetVerificationSource(func(context.Context, string) (string, string) {
		return currentRev, currentDigest
	})

	snapOnlyFailed := progress.Snapshot{Rows: []progress.Row{failedRow}}.WithDocumentVersion(2)
	svc, sess, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svc.Verification = verifSvc

	dispBlocked := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if dispBlocked == nil || dispBlocked.Status != promptresult.EligibilityStatusBlockedReport ||
		dispBlocked.AllowsOrdinaryCompletion() || !dispBlocked.AllowsBlockedReport() || dispBlocked.PendingProgressCount != 1 {
		t.Fatalf("host-verified current failed-verification pending row must yield blocked_report (not ordinary completion), got %+v", dispBlocked)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Full gate failed.\n[verify: blocked - Full gate exited 255]", blockedDraft, "implement_investigate", true, nil, true); blocked || reject != nil {
		t.Fatalf("BeforeFinish must allow valid blocked verification closeout: blocked=%v reject=%v", blocked, reject)
	}

	// Ordinary, successful, and malformed drafts must stay blocked on the pending failed row.
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "All done.", ordinaryDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != progressOpenBeforeCloseoutCode {
		t.Fatalf("ordinary draft on pending failed row must block with %s: blocked=%v reject=%v", progressOpenBeforeCloseoutCode, blocked, reject)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "All tests passed.\n[verify: project - go test ./... passed]", successDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != progressOpenBeforeCloseoutCode {
		t.Fatalf("successful draft on pending failed row must block with %s: blocked=%v reject=%v", progressOpenBeforeCloseoutCode, blocked, reject)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Full gate failed.\n[verify: blocked]", invalidBlockedDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != progressOpenBeforeCloseoutCode {
		t.Fatalf("invalid blocked draft (missing reason) must block with %s: blocked=%v reject=%v", progressOpenBeforeCloseoutCode, blocked, reject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion on blocked_report pending row = %v, want ErrCloseoutStopped", err)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierBlockedReport); err != nil {
		t.Fatalf("AssertCompletion with blocked-report mode and clear gates = %v, want nil", err)
	}
	// Independent workflow gates must still reject an otherwise valid blocked report.
	svcGated, sessGated, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svcGated.Verification = verifSvc
	svcGated.SetWorkflow(&WorkflowDomains{
		Policy: stubReportPhasePolicy{
			closeoutGate: workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "review", OpenLeaves: []string{"verdict"}},
		},
	})
	if err := svcGated.AssertCompletion(t.Context(), sessGated, promptresult.CompletionBarrierBlockedReport); err == nil {
		t.Fatal("blocked report must fail when an independent workflow gate is open")
	} else if reject, ok := guidance.RefusalFromError(err); !ok || reject.Code() != workflowGatesOpenCode {
		t.Fatalf("open workflow gate refusal = %v, want %s", err, workflowGatesOpenCode)
	}
	wantCompletionErr := errors.New("workflow phase incomplete")
	svcCompErr, sessCompErr, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svcCompErr.Verification = verifSvc
	svcCompErr.SetWorkflow(&WorkflowDomains{
		Policy: stubReportPhasePolicy{completionErr: wantCompletionErr},
	})
	if err := svcCompErr.AssertCompletion(t.Context(), sessCompErr, promptresult.CompletionBarrierBlockedReport); !errors.Is(err, wantCompletionErr) {
		t.Fatalf("AssertSessionCompletion error = %v, want %v", err, wantCompletionErr)
	}

	// Negative control: missing settlement reader fails closed (stays blocked).
	verifNoSettlements := sessionverification.New(nil, nil, nil, nil)
	verifNoSettlements.SetVerificationSource(func(context.Context, string) (string, string) {
		return currentRev, currentDigest
	})
	svcNoSett, sessNoSett, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svcNoSett.Verification = verifNoSettlements
	dispNoSett := svcNoSett.CheckReportEligibility(t.Context(), sessNoSett, history, "implement_investigate", nil)
	if dispNoSett == nil || dispNoSett.AllowsOrdinaryCompletion() || dispNoSett.AllowsBlockedReport() || dispNoSett.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("missing settlement reader must fail closed, got %+v", dispNoSett)
	}

	// Negative control: stale verification (source changed since failure) still blocks.
	currentRev, currentDigest = "rev-newer", "digest-newer"
	dispStale := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if dispStale == nil || dispStale.AllowsOrdinaryCompletion() || dispStale.AllowsBlockedReport() || dispStale.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("stale failed-verification pending row must stay blocked, got %+v", dispStale)
	}
	currentRev, currentDigest = "rev-current", "digest-current"

	// Negative control: missing ReceiptID fails closed (stays blocked).
	noReceiptRow := failedRow
	noReceiptRow.Verification = &progress.VerificationRecord{
		Objective: failedRow.Verification.Objective,
		Decision:  progress.VerificationDecision{Status: "failed"},
	}
	svcNoRcpt, sessNoRcpt, _ := newEligibilityTestService(t, idleState, progress.Snapshot{Rows: []progress.Row{noReceiptRow}}.WithDocumentVersion(4))
	svcNoRcpt.Verification = verifSvc
	dispNoRcpt := svcNoRcpt.CheckReportEligibility(t.Context(), sessNoRcpt, history, "implement_investigate", nil)
	if dispNoRcpt == nil || dispNoRcpt.AllowsOrdinaryCompletion() || dispNoRcpt.AllowsBlockedReport() || dispNoRcpt.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("failed-verification row without ReceiptID must fail closed, got %+v", dispNoRcpt)
	}

	// Negative control: non-source_tree artifact fails closed (stays blocked).
	nonSourceRow := failedRow
	nonSourceRow.Verification = &progress.VerificationRecord{
		Objective: progress.VerificationObjective{
			Artifact: progress.VerificationArtifact{Kind: "deployment", Identity: "prod", Version: "v1"},
		},
		Decision: progress.VerificationDecision{ReceiptID: "rcpt-deploy-1", Status: "failed"},
	}
	svcNonSrc, sessNonSrc, _ := newEligibilityTestService(t, idleState, progress.Snapshot{Rows: []progress.Row{nonSourceRow}}.WithDocumentVersion(5))
	svcNonSrc.Verification = verifSvc
	dispNonSrc := svcNonSrc.CheckReportEligibility(t.Context(), sessNonSrc, history, "implement_investigate", nil)
	if dispNonSrc == nil || dispNonSrc.AllowsOrdinaryCompletion() || dispNonSrc.AllowsBlockedReport() || dispNonSrc.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("non-source_tree failed-verification row must fail closed, got %+v", dispNonSrc)
	}

	// Negative control: remaining ordinary pending work still blocks.
	snapMixed := progress.Snapshot{
		Rows: []progress.Row{failedRow, {ID: "p3", State: progress.ProgressStatePending, Label: "Unfinished step"}},
	}.WithDocumentVersion(3)
	svcMixed, sessMixed, _ := newEligibilityTestService(t, idleState, snapMixed)
	svcMixed.Verification = verifSvc
	dispMixed := svcMixed.CheckReportEligibility(t.Context(), sessMixed, history, "implement_investigate", nil)
	if dispMixed == nil || dispMixed.AllowsOrdinaryCompletion() || dispMixed.AllowsBlockedReport() || dispMixed.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("must still block when ordinary pending rows remain alongside failed verification, got %+v", dispMixed)
	}
}

func TestCheckReportEligibility_WorkflowReportPhaseAccounting(t *testing.T) {
	snap := progress.Snapshot{
		RunID: "run-survey-1",
		Rows:  []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "Survey"}},
	}.WithDocumentVersion(2)
	reportPhasePolicy := &WorkflowDomains{
		Policy: stubReportPhasePolicy{
			state: workflowfacts.WorkflowPhaseGuardState{
				Phase:                 "report",
				ReportPhaseDeclared:   true,
				ReportCloseoutPending: false,
			},
		},
	}
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Start survey"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Deliver the completed security assessment."},
	}

	// Accounted workers permit report-phase completion and never classify as SideReply.
	accountedState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{
					Key:           workeroutcomes.WorkerRoundKey{WorkerID: "w-survey", Ordinal: 1, JobID: "job-survey-1"},
					State:         workerstate.Idle,
					OutcomeStatus: "complete",
					Accounted:     true,
				},
			},
		},
	}
	svc, sess, _ := newEligibilityTestService(t, accountedState, snap)
	svc.SetWorkflow(reportPhasePolicy)
	disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if disp == nil || disp.IsSideReply() || !disp.AllowsOrdinaryCompletion() {
		t.Fatalf("report phase with accounted workers must be eligible (not side reply), got %+v", disp)
	}

	// Negative control: an unaccounted/late worker result in report phase MUST still block.
	unaccountedState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{
					Key:             workeroutcomes.WorkerRoundKey{WorkerID: "w-late", Ordinal: 1, JobID: "job-late-1"},
					State:           workerstate.Delivered,
					OutcomeStatus:   "complete",
					Unaccounted:     true,
					UnaccountedJobs: []string{"job-late-1"},
				},
			},
		},
	}
	svcUnacc, sessUnacc, _ := newEligibilityTestService(t, unaccountedState, snap)
	svcUnacc.SetWorkflow(reportPhasePolicy)
	dispUnacc := svcUnacc.CheckReportEligibility(t.Context(), sessUnacc, history, "implement_investigate", nil)
	if dispUnacc == nil || dispUnacc.IsSideReply() || dispUnacc.Status != promptresult.EligibilityStatusBlocked {
		t.Fatalf("unaccounted worker in report phase must still block (not side reply), got %+v", dispUnacc)
	}
}
