package turnguards

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"math"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/citationmd"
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
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/internal/workerstate"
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

func failedVerificationFixture(t *testing.T) (progress.Row, *sessionverification.Service) {
	t.Helper()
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

	db := testdbfixture.Open(t, "verification.db")
	testdbseed.InsertSession(t, db, "coord-1", "proj-1")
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

	verifSvc := sessionverification.New(nil, nil, nil, nil)
	verifSvc.SetSettlementReader(rec)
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
	blockedDraft := guidance.CloseoutDraft{
		Synthesis:    "Full gate failed.",
		Verification: &verification.Assessment{Method: verification.Blocked, Reason: "Full gate exited 255"},
	}
	ordinaryDraft := guidance.CloseoutDraft{Synthesis: "All done."}
	successDraft := guidance.CloseoutDraft{
		Synthesis:    "All tests passed.",
		Verification: &verification.Assessment{Method: verification.Project, Reason: "go test ./... passed"},
	}
	invalidBlockedDraft := guidance.CloseoutDraft{
		Synthesis:    "Full gate failed.",
		Verification: &verification.Assessment{Method: verification.Blocked},
	}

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
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Full gate failed.\n[verify: blocked - Full gate exited 255]", blockedDraft, "implement_investigate", true, nil, true); blocked || reject != nil {
		t.Fatalf("BeforeFinish must allow valid blocked verification closeout: blocked=%v reject=%v", blocked, reject)
	}

	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "All done.", ordinaryDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout {
		t.Fatalf("ordinary draft on pending failed row must block with %s: blocked=%v reject=%v", policycode.ProgressOpenBeforeCloseout, blocked, reject)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "All tests passed.\n[verify: project - go test ./... passed]", successDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout {
		t.Fatalf("successful draft on pending failed row must block with %s: blocked=%v reject=%v", policycode.ProgressOpenBeforeCloseout, blocked, reject)
	}
	if reject, blocked := svc.BeforeFinish(t.Context(), sess, history, "Full gate failed.\n[verify: blocked]", invalidBlockedDraft, "implement_investigate", true, nil, true); !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout {
		t.Fatalf("invalid blocked draft (missing reason) must block with %s: blocked=%v reject=%v", policycode.ProgressOpenBeforeCloseout, blocked, reject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); !errors.Is(err, guidance.ErrCloseoutStopped) {
		t.Fatalf("AssertCompletion on blocked_report pending row = %v, want ErrCloseoutStopped", err)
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
	for _, unread := range []error{nil, errors.New("run unreadable")} {
		svcUnacc.SetWorkflow(&WorkflowDomains{Policy: stubReportPhasePolicy{readErr: unread}})
		got := svcUnacc.CheckReportEligibility(t.Context(), sessUnacc, history, "implement_investigate", nil)
		if got == nil || got.IsSideReply() != (unread == nil) {
			t.Fatalf("side reply with report phase read %v = %+v", unread, got)
		}
	}
}
