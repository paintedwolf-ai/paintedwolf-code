package turnguards

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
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
	s.state.WorkersUnread = s.err
	sr := workeroutcomes.SessionReading{State: s.state, Parent: s.reading}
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
	svc := New(store, nil, policy, nil, nil, state, nil, nil, nil, nil, closeoutSvc, nil, nil)
	svc.SetProgress(prog)
	return svc, sess, closeoutSvc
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

type stubReportPhasePolicy struct {
	WorkflowPolicy
	state         workflowfacts.ReportPhase
	readErr       error
	closeoutGate  workflowfacts.WorkflowCloseoutGateState
	completionErr error
}

func (s stubReportPhasePolicy) ReportPhase(context.Context, string) (workflowfacts.ReportPhase, error) {
	return s.state, s.readErr
}

func (s stubReportPhasePolicy) ActiveCloseoutGateState(context.Context, string) (workflowfacts.WorkflowCloseoutGateState, error) {
	return s.closeoutGate, nil
}

func (s stubReportPhasePolicy) AssertSessionCompletion(context.Context, string) error {
	return s.completionErr
}

func (s stubReportPhasePolicy) ActiveReviewVerdictPending(context.Context, string) (bool, error) {
	return false, nil
}

func TestCheckReportEligibility_AssignmentAdoptionUsesStructuredFacts(t *testing.T) {
	settledState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}, State: api.WorkerStateDelivered, OutcomeStatus: "partial", Unaccounted: true},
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
			name: "different execution contract cannot prove a read-only turn",
			extra: []api.Message{
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
					Tool: "read", Outcome: api.ToolResultOutcomeCompleted,
					Invocation: &api.InvocationReceipt{Tool: "read", ContractDigest: "other-contract"},
				}},
			},
		},
		{
			name: "refused mutating tool stays side reply",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c2", Name: "write"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "write", ToolCallID: "c2", Outcome: api.ToolResultOutcomeRejected}},
			},
			turnTools:     []string{"write"},
			wantSideReply: true,
		},
		{
			name: "equivalent mutating contract tool adopts assignment",
			extra: []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c3", Name: "write"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "write", ToolCallID: "c3", Outcome: api.ToolResultOutcomeCompleted}},
			},
			turnTools:     []string{"write"},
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
					Outcome:   api.ToolResultOutcomeError,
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

// settledRun is the only finished run of a check.
type settledRun invocation.VerificationSettlement

func (r settledRun) ListCheckRuns(context.Context, string) ([]invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return nil, []invocation.VerificationSettlement{invocation.VerificationSettlement(r)}, nil
}

func (r settledRun) ReadCheckLedger(context.Context, string) (progress.Snapshot, []invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return progress.Snapshot{}, nil, []invocation.VerificationSettlement{invocation.VerificationSettlement(r)}, nil
}

// unreadRuns are check runs that cannot be read.
type unreadRuns struct{ err error }

func (r unreadRuns) ListCheckRuns(context.Context, string) ([]invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return nil, nil, r.err
}

func (r unreadRuns) ReadCheckLedger(context.Context, string) (progress.Snapshot, []invocation.ProgramObjectiveBinding, []invocation.VerificationSettlement, error) {
	return progress.Snapshot{}, nil, nil, r.err
}

// Nothing ends while the runs of its checks cannot be read, and the refusal
// carries why.
func TestCloseoutNamesAnUnreadCheckRun(t *testing.T) {
	failedRow, verifSvc := failedVerificationFixture(t)
	verifSvc.SetRevisionSource(func(context.Context, string) (string, string) { return "rev-current", "digest-current" })
	unread := errors.New("runs cannot be read")
	verifSvc.SetSettlementReader(unreadRuns{unread})
	svc, sess, _ := newEligibilityTestService(t, stubParentState{
		reading: workeroutcomes.ParentReading{Known: true, Generation: 1},
	}, progress.Snapshot{Rows: []progress.Row{failedRow}}.WithDocumentVersion(2))
	svc.Verification = verifSvc
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Run full gate"}}
	reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Done.", guidance.CloseoutDraft{Synthesis: "Done."}, "implement_investigate", true, nil, false)
	if !blocked || reject == nil || !strings.Contains(reject.Copy["message"]+reject.Error(), unread.Error()) {
		t.Fatalf("closeout with unread runs: blocked=%v refusal=%v", blocked, reject)
	}
}

func failedVerificationFixture(t *testing.T) (progress.Row, *sessionverification.Service) {
	t.Helper()
	failedRow := progress.Row{
		ID:    "p2",
		State: progress.ProgressStatePending,
		Label: "Run full verification gate",
		Verification: &progress.VerificationRecord{
			CheckID: 2,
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

	verifSvc := sessionverification.New(nil, nil, nil, nil)
	verifSvc.SetSettlementReader(settledRun{
		ProgramID:         "prog-full-fail-1",
		SessionID:         "coord-1",
		RootSessionID:     "coord-1",
		TurnID:            "u1",
		ObjectiveID:       "p2",
		CheckID:           2,
		ToolCallID:        "call-full-fail-1",
		ChildReceiptID:    "rcpt-full-fail-1",
		RunDisposition:    "exact",
		ExecutionState:    "executed",
		ObservedVerdict:   "failed",
		ObjectiveDecision: "failed",
		SourceRevision:    "rev-current",
		SourceRootDigest:  "digest-current",
	})
	return failedRow, verifSvc
}

func TestCheckReportEligibility_BlockedVerificationProgressRows(t *testing.T) {
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{Known: true, Generation: 1},
	}
	failedRow, verifSvc := failedVerificationFixture(t)
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Run full gate"},
	}
	blockedDraft := guidance.CloseoutDraft{Synthesis: "Full gate failed."}

	currentRev, currentDigest := "rev-current", "digest-current"
	verifSvc.SetRevisionSource(func(context.Context, string) (string, string) {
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
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Full gate failed.", blockedDraft, "implement_investigate", true, nil, true); blocked || reject != nil {
		t.Fatalf("BeforeFinish must allow host-verified blocked verification closeout: blocked=%v reject=%v", blocked, reject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion on blocked_report pending row = %v, want ErrCloseoutStopped", err)
	} else if refusal, ok := guidance.RefusalFromError(err); !ok || refusal.Code() != policycode.ProgressOpenBeforeCloseout ||
		!strings.Contains(refusal.Copy["message"], "open steps") {
		t.Fatalf("refusal = %+v, want its code and what is still open in words", refusal)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierBlockedReport); err != nil {
		t.Fatalf("AssertCompletion with blocked-report mode and clear gates = %v, want nil", err)
	}
	svcGated, sessGated, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svcGated.Verification = verifSvc
	svcGated.SetWorkflow(&WorkflowDomains{
		Policy: stubReportPhasePolicy{
			closeoutGate: workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "review", OpenLeaves: []string{"verdict"}},
		},
	})
	if err := svcGated.AssertCompletion(t.Context(), sessGated, promptresult.CompletionBarrierBlockedReport); err == nil {
		t.Fatal("blocked report must fail when an independent workflow gate is open")
	} else if reject, ok := guidance.RefusalFromError(err); !ok || reject.Code() != policycode.WorkflowGatesOpenBeforeCloseout {
		t.Fatalf("open workflow gate refusal = %v, want %s", err, policycode.WorkflowGatesOpenBeforeCloseout)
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

	verifNoSettlements := sessionverification.New(nil, nil, nil, nil)
	verifNoSettlements.SetRevisionSource(func(context.Context, string) (string, string) {
		return currentRev, currentDigest
	})
	svcNoSett, sessNoSett, _ := newEligibilityTestService(t, idleState, snapOnlyFailed)
	svcNoSett.Verification = verifNoSettlements
	dispNoSett := svcNoSett.CheckReportEligibility(t.Context(), sessNoSett, history, "implement_investigate", nil)
	if dispNoSett == nil || dispNoSett.AllowsOrdinaryCompletion() || dispNoSett.AllowsBlockedReport() || dispNoSett.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("missing settlement reader must fail closed, got %+v", dispNoSett)
	}

	currentRev, currentDigest = "rev-newer", "digest-newer"
	dispStale := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
	if dispStale == nil || dispStale.AllowsOrdinaryCompletion() || dispStale.AllowsBlockedReport() || dispStale.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("stale failed-verification pending row must stay blocked, got %+v", dispStale)
	}
	currentRev, currentDigest = "rev-current", "digest-current"

	noReceiptRow := failedRow
	noReceiptRow.Verification = &progress.VerificationRecord{
		CheckID:   2,
		Objective: failedRow.Verification.Objective,
		Decision:  progress.VerificationDecision{Status: "failed"},
	}
	svcNoRcpt, sessNoRcpt, _ := newEligibilityTestService(t, idleState, progress.Snapshot{Rows: []progress.Row{noReceiptRow}}.WithDocumentVersion(4))
	svcNoRcpt.Verification = verifSvc
	dispNoRcpt := svcNoRcpt.CheckReportEligibility(t.Context(), sessNoRcpt, history, "implement_investigate", nil)
	if dispNoRcpt == nil || dispNoRcpt.AllowsOrdinaryCompletion() || dispNoRcpt.AllowsBlockedReport() || dispNoRcpt.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("failed-verification row without ReceiptID must fail closed, got %+v", dispNoRcpt)
	}

	nonSourceRow := failedRow
	nonSourceRecord := *failedRow.Verification
	nonSourceRecord.Objective.Artifact.Kind = "deployment"
	nonSourceRow.Verification = &nonSourceRecord
	svcNonSrc, sessNonSrc, _ := newEligibilityTestService(t, idleState, progress.Snapshot{Rows: []progress.Row{nonSourceRow}}.WithDocumentVersion(5))
	svcNonSrc.Verification = verifSvc
	dispNonSrc := svcNonSrc.CheckReportEligibility(t.Context(), sessNonSrc, history, "implement_investigate", nil)
	if dispNonSrc == nil || dispNonSrc.AllowsOrdinaryCompletion() || dispNonSrc.AllowsBlockedReport() || dispNonSrc.BlockReason != string(workeroutcomes.EligibilityBlockOpenProgress) {
		t.Fatalf("non-source_tree failed-verification row must fail closed, got %+v", dispNonSrc)
	}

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
			state: workflowfacts.ReportPhase{Phase: "report", Declared: true},
		},
	}
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Start survey"},
		{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Deliver the completed security assessment."},
	}

	accountedState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{
					Key:           workeroutcomes.WorkerRoundKey{WorkerID: "w-survey", Ordinal: 1, JobID: "job-survey-1"},
					State:         api.WorkerStateIdle,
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

	unaccountedState := stubParentState{
		reading: workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{
					Key:             workeroutcomes.WorkerRoundKey{WorkerID: "w-late", Ordinal: 1, JobID: "job-late-1"},
					State:           api.WorkerStateDelivered,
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
	for _, unread := range []error{nil, errors.New("run unreadable")} {
		svcUnacc.SetWorkflow(&WorkflowDomains{Policy: stubReportPhasePolicy{readErr: unread}})
		got := svcUnacc.CheckReportEligibility(t.Context(), sessUnacc, history, "implement_investigate", nil)
		if got == nil || got.IsSideReply() != (unread == nil) {
			t.Fatalf("side reply with report phase read %v = %+v", unread, got)
		}
	}
}

type stubSourceVerifyWorkflow struct {
	required bool
	err      error
}

func (s stubSourceVerifyWorkflow) ActivePhaseRequiresEvidence(context.Context, string, string) (bool, error) {
	return s.required, s.err
}

func TestCheckReportEligibility_SourceVerifyBlockerAndPhaseGuard(t *testing.T) {
	idleState := stubParentState{
		reading: workeroutcomes.ParentReading{Known: true, Generation: 1},
	}
	now := time.Now().UTC()
	history := []api.Message{{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Verify changes", CreatedAt: now}}

	newSvc := func(t *testing.T, snap progress.Snapshot, required bool, reqErr error, closeoutGate workflowfacts.WorkflowCloseoutGateState, reportAhead bool) (*Service, *api.Session, *sessionverification.Service, *inspector.JSONLStore) {
		t.Helper()
		svc, sess, _ := newEligibilityTestService(t, idleState, snap)
		sess.ProjectID, sess.WorkspacePath = "proj-1", t.TempDir()
		store := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
		verif := sessionverification.New(nil, nil, nil, nil)
		verif.SetDataDir(t.TempDir())
		verif.SetEvidenceStore(store)
		verif.SetWorkflow(stubSourceVerifyWorkflow{required: required, err: reqErr})
		verif.SetRevisionSource(func(context.Context, string) (string, string) {
			return "rev-1", "root-1"
		})
		svc.Verification = verif
		svc.SetWorkflow(&WorkflowDomains{
			Policy: stubReportPhasePolicy{
				state:        workflowfacts.ReportPhase{Phase: "implement", Declared: reportAhead, Ahead: reportAhead},
				closeoutGate: closeoutGate,
			},
		})
		return svc, sess, verif, store
	}

	appendFailure := func(t *testing.T, verif *sessionverification.Service, store *inspector.JSONLStore, sess *api.Session) {
		t.Helper()
		rec := evidence.Record{
			GateType:    string(evidence.GateTypeVerify),
			RunID:       sess.ID,
			Slot:        sessionverification.VerifySlot,
			GateVerdict: string(evidence.GateVerdictFailed),
			RecordedAt:  now.Add(time.Second).Format(time.RFC3339Nano),
			Artifacts: map[string]any{
				"check_id":           "chk-1",
				"is_check":           true,
				"producer":           sessionverification.ProducerVerify,
				"command":            "go test ./...",
				"cwd":                ".",
				"source_revision":    "rev-1",
				"source_root_digest": "root-1",
			},
		}
		testutil.FailErr(t, "append failure", store.Append(t.Context(), verif.EvidenceRootFor(sess), rec))
	}

	t.Run("single current failure with zero progress rows yields blocked_report not ordinary completion", func(t *testing.T) {
		emptySnap := progress.Snapshot{}.WithDocumentVersion(1)
		verifyGate := workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "implement", OpenLeaves: []string{"evidence_passed:verify"}}
		svc, sess, verif, store := newSvc(t, emptySnap, true, nil, verifyGate, true)
		svc.SetWorkflow(&WorkflowDomains{
			Policy: stubReportPhasePolicy{
				state:         workflowfacts.ReportPhase{Phase: "implement", Declared: true, Ahead: true},
				closeoutGate:  verifyGate,
				completionErr: &workflowfacts.IncompleteCloseoutError{State: verifyGate},
			},
		})
		appendFailure(t, verif, store, sess)

		disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
		if disp == nil || disp.Status != promptresult.EligibilityStatusBlockedReport || disp.AllowsOrdinaryCompletion() || !disp.AllowsBlockedReport() {
			t.Fatalf("source verify failure with zero progress rows must yield blocked_report, got %+v", disp)
		}
		if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Tests failed with exit 1.", guidance.ParseCloseoutDraft("Tests failed with exit 1.", citationmd.Options{}), "implement_investigate", true, nil, true); blocked || reject != nil {
			t.Fatalf("BeforeFinish must allow blocked report in earlier phase on current failure: blocked=%v reject=%v", blocked, reject)
		}
		if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
			t.Fatalf("ordinary barrier must refuse blocked report: %v", err)
		}
		if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierBlockedReport); err != nil {
			t.Fatalf("blocked-report barrier with typed verify-only incomplete gate must succeed: %v", err)
		}

		// Adding a non-verify leaf to the final typed incomplete gate while keeping
		// the earlier closeoutGate identical must be refused.
		extraGate := workflowfacts.WorkflowCloseoutGateState{
			Gated:      true,
			Phase:      "implement",
			OpenLeaves: []string{"evidence_passed:verify", "approval:human"},
		}
		svc.SetWorkflow(&WorkflowDomains{
			Policy: stubReportPhasePolicy{
				state:         workflowfacts.ReportPhase{Phase: "implement", Declared: true, Ahead: true},
				closeoutGate:  verifyGate,
				completionErr: &workflowfacts.IncompleteCloseoutError{State: extraGate},
			},
		})
		if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierBlockedReport); err == nil {
			t.Fatal("blocked-report barrier must refuse typed incomplete gate with non-verify leaf")
		}
	})

	t.Run("unavailable execution with zero progress rows yields blocked_report", func(t *testing.T) {
		emptySnap := progress.Snapshot{}.WithDocumentVersion(1)
		verifyGate := workflowfacts.WorkflowCloseoutGateState{Gated: true, Phase: "implement", OpenLeaves: []string{"evidence_passed:verify"}}
		svc, sess, _, _ := newSvc(t, emptySnap, true, nil, verifyGate, false)
		svc.SetWorkflow(&WorkflowDomains{
			Policy: stubReportPhasePolicy{
				state:         workflowfacts.ReportPhase{Phase: "implement"},
				closeoutGate:  verifyGate,
				completionErr: &workflowfacts.IncompleteCloseoutError{State: verifyGate},
			},
		})
		noExecCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"read"}))
		disp := svc.CheckReportEligibility(noExecCtx, sess, history, "implement_investigate", nil)
		if disp == nil || disp.Status != promptresult.EligibilityStatusBlockedReport || disp.AllowsOrdinaryCompletion() || !disp.AllowsBlockedReport() {
			t.Fatalf("unavailable execution must yield blocked_report, got %+v", disp)
		}
		if reject, blocked := svc.BeforeFinish(noExecCtx, sess, history, "Execution tool unavailable.", guidance.ParseCloseoutDraft("Execution tool unavailable.", citationmd.Options{}), "implement_investigate", true, nil, true); blocked || reject != nil {
			t.Fatalf("BeforeFinish must allow blocked report for unavailable execution: blocked=%v reject=%v", blocked, reject)
		}
		if err := svc.AssertCompletion(noExecCtx, sess, promptresult.CompletionBarrierBlockedReport); err != nil {
			t.Fatalf("blocked-report barrier with verify-only gate must succeed when execution is unavailable: %v", err)
		}
	})

	t.Run("unrelated open progress row stays blocked despite source failure", func(t *testing.T) {
		openSnap := progress.Snapshot{Rows: []progress.Row{{ID: "p1", State: progress.ProgressStatePending, Label: "Implement feature"}}}.WithDocumentVersion(1)
		svc, sess, verif, store := newSvc(t, openSnap, true, nil, workflowfacts.WorkflowCloseoutGateState{}, false)
		appendFailure(t, verif, store, sess)
		disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
		if disp == nil || disp.Status != promptresult.EligibilityStatusBlocked || disp.AllowsBlockedReport() {
			t.Fatalf("unrelated open progress must remain blocked, got %+v", disp)
		}
	})

	t.Run("read failure keeps eligibility unknown", func(t *testing.T) {
		emptySnap := progress.Snapshot{}.WithDocumentVersion(1)
		svc, sess, _, _ := newSvc(t, emptySnap, true, errors.New("workflow store unreadable"), workflowfacts.WorkflowCloseoutGateState{}, false)
		disp := svc.CheckReportEligibility(t.Context(), sess, history, "implement_investigate", nil)
		if disp == nil || disp.Status != promptresult.EligibilityStatusUnknown {
			t.Fatalf("read failure must yield unknown, got %+v", disp)
		}
	})
}

// Whoever is refused a blocked report learns which work holds it back.
func TestRefusedBlockedReportNamesTheWorkThatHoldsIt(t *testing.T) {
	key := workeroutcomes.WorkerRoundKey{WorkerID: "w1", Ordinal: 1, JobID: "j1"}
	seen := map[string]string{}
	for name, reading := range map[string]workeroutcomes.ParentReading{
		"undecided changes":   {PendingOverlayJobs: []string{"j1"}},
		"a worker's question": {Workers: []workeroutcomes.WorkerReading{{Key: key, State: api.WorkerStateAsking}}},
		"a running worker":    {Workers: []workeroutcomes.WorkerReading{{Key: key, State: api.WorkerStateWorking}}},
		"an unread result":    {Workers: []workeroutcomes.WorkerReading{{Key: key, State: api.WorkerStateDelivered, Unaccounted: true}}},
	} {
		reading.Known, reading.Generation = true, 1
		svc, sess, _ := newEligibilityTestService(t, stubParentState{reading: reading}, progress.Snapshot{}.WithDocumentVersion(1))
		err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierBlockedReport)
		var refusal *guidance.Refusal
		if !errors.Is(err, guidance.ErrCloseoutStopped) || !errors.As(err, &refusal) {
			t.Fatalf("%s: AssertCompletion = %v, want a refusal", name, err)
		}
		message := refusal.Copy["message"]
		if other, taken := seen[message]; message == "" || taken {
			t.Fatalf("%s is refused with %q, the same as %s", name, message, other)
		}
		seen[message] = name
	}
}
