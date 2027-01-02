package turnguards

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubProfiles struct{}

func (stubProfiles) PromptToolProfile(context.Context, *api.Session) (string, error) {
	return "full", nil
}

type stubState struct {
	state    surface.ImplementSessionState
	progress Progress
}

func (s stubState) ForSession(context.Context, *api.Session) surface.ImplementSessionState {
	return s.state
}

func (s stubState) ForSessionWithReading(ctx context.Context, sess *api.Session) workeroutcomes.SessionReading {
	sr := workeroutcomes.SessionReading{
		State:  s.state,
		Parent: readingFromImplementState(s.state),
	}
	if s.progress != nil && sess != nil {
		sr.Progress, sr.ProgressErr = s.progress.Snapshot(ctx, sess.ID)
	}
	return sr
}

func readingFromImplementState(state surface.ImplementSessionState) workeroutcomes.ParentReading {
	reading := workeroutcomes.ParentReading{
		Generation:         state.WorkerGeneration,
		Known:              state.WorkersUnread == nil,
		PendingOverlayJobs: append([]string(nil), state.PendingOverlayIDs...),
	}
	for i := 0; i < state.WorkersInFlight; i++ {
		id := fmt.Sprintf("worker-%d", i+1)
		reading.Workers = append(reading.Workers, workeroutcomes.WorkerReading{
			Key:   workeroutcomes.WorkerRoundKey{WorkerID: id, Ordinal: 1, JobID: "job-" + id},
			State: api.WorkerStateWorking,
		})
	}
	for _, jobID := range state.DeliveredJobIDs {
		reading.Workers = append(reading.Workers, workeroutcomes.WorkerReading{
			Key:         workeroutcomes.WorkerRoundKey{WorkerID: "delivered-" + jobID, Ordinal: 1, JobID: jobID},
			State:       api.WorkerStateDelivered,
			Unaccounted: true,
		})
	}
	return reading
}

type stubProgress struct {
	snap progress.Snapshot
	err  error
}

func (s *stubProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return s.snap, s.err
}

type stubSessions struct {
	sess *api.Session
}

func (s stubSessions) Get(context.Context, string) (*api.Session, error) {
	return s.sess, nil
}

type stubSurface struct{}

func (stubSurface) PromptTurnSurfaceID(string) string { return "implement_routing" }

type stubFeedback struct{}

func (stubFeedback) RenderResult(_ context.Context, _ string, res *oar.PipelineResult) (*guidance.Refusal, bool, error) {
	if res == nil || res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		return nil, false, nil
	}
	return guidance.NewRefusal(res.Decision.Code, res.Decision.Code.String()), true, nil
}

func (stubFeedback) DeliverPostToolResult(_ context.Context, _ string, output string, _ *oar.PipelineResult) (string, guidance.ToolResultFacts) {
	return output, guidance.ToolResultFacts{}
}

func preInvokeService(t *testing.T, state State) *Service {
	t.Helper()
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadEffectivePolicy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorPreInvoke)

	policy := policyfacts.New(stubProfiles{})
	policy.SetSources(nil, nil, nil, stubFeedback{}, nil)
	policy.SetPipeline(pipeline)

	svc := New(nil, nil, policy, nil, nil, state, nil, nil, nil, nil, nil, nil, nil)
	svc.SetSurface(stubSurface{})
	return svc
}

// No worker goes out while it is unknown whether the run waits for a person.
func TestAWorkerRowWaitsWhileItsWorkflowIsUnread(t *testing.T) {
	unread := errors.New("run cannot be read")
	svc := preInvokeService(t, stubState{state: surface.ImplementSessionState{WorkflowUnread: unread}})
	sess := &api.Session{ID: "coord-1", Posture: api.SessionPostureBuild}
	svc.store = stubSessions{sess: sess}
	if err := svc.BeforeWorkerRow(t.Context(), sess.ID, map[string]any{
		"agent_type": "path-explorer", "brief": map[string]any{"goal": "work", "done_when": []any{"done"}},
	}, nil); !errors.Is(err, unread) {
		t.Fatalf("a worker row while the workflow is unread = %v", err)
	}
}

func TestBeforeToolObservesWaitVisibility(t *testing.T) {
	svc := preInvokeService(t, stubState{})
	sess := &api.Session{ID: "coord-1", Posture: api.SessionPostureBuild}
	svc.store = stubSessions{sess: sess}
	history := []api.Message{{
		Role:      api.MessageRoleAssistant,
		Content:   "Still running",
		ToolCalls: []api.ToolCall{{ID: "wait-1", Name: "command"}},
	}}
	svc.messages = func(context.Context, string) ([]api.Message, error) { return history, nil }

	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}))
	if _, _, err := svc.BeforeTool(ctx, sess, history, "command", map[string]any{"command": `wait "SELECT id FROM tasks WHERE state = 'done'"`}); err != nil {
		t.Fatalf("BeforeTool should defer wait visibility until the wait would block, got %v", err)
	}
	err := svc.BeforeWait(ctx, sess.ID, "wait-1")
	refusal, rejected := guidance.RefusalFromError(err)
	if !rejected || refusal.Code().String() != policycode.WaitHiddenText.String() {
		t.Fatalf("expected %s refusal from BeforeWait, got %v", policycode.WaitHiddenText, err)
	}
}

type unreadableLedger struct{ err error }

func (unreadableLedger) Get(context.Context, string) (*api.Session, error) { return nil, nil }
func (s unreadableLedger) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, s.err
}

func TestMidTurnEvidenceUnreadable(t *testing.T) {
	offline := unreadableLedger{err: errors.New("offline")}
	for _, tc := range []struct {
		name string
		svc  *Service
		want bool
	}{
		{name: "no ledger wired", svc: &Service{}},
		{name: "no evidence service", svc: &Service{Verification: &sessionverification.Service{}}},
		{name: "readable", svc: &Service{Verification: &sessionverification.Service{Evidence: closeoutevidence.New(unreadableLedger{}, unreadableLedger{})}}},
		{name: "read fails", svc: &Service{Verification: &sessionverification.Service{Evidence: closeoutevidence.New(offline, offline)}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.midTurnEvidenceUnreadable(t.Context(), "coord-1", nil); got != tc.want {
				t.Fatalf("unreadable = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBeforeFinishSkipsHostNoToolTurnWhenInvokeDisallowed(t *testing.T) {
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

	sess := &api.Session{ID: "coord-1", Posture: api.SessionPostureBuild}
	state := stubState{state: surface.ImplementSessionState{WorkersInFlight: 1}}
	svc := New(stubSessions{sess: sess}, nil, policy, nil, nil, state, nil, nil, nil, nil, closeouts.New(stubSessions{sess: sess}), nil, nil)

	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, nil, "Final summary.", guidance.CloseoutDraft{}, surface.SurfaceImplementDispatch, false, nil, false,
	)
	if blocked || reject != nil {
		t.Fatalf("BeforeFinish with invokeAllowed=false blocked: blocked=%v reject=%v", blocked, reject)
	}
}

func TestBeforeFinishPrioritizesOpenProgressAndStopsOnExhaustion(t *testing.T) {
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

	sess := &api.Session{ID: "coord-1", Posture: api.SessionPostureBuild}
	store := stubSessions{sess: sess}
	closeoutSvc := closeouts.New(store)
	progressStore := &stubProgress{snap: progress.Snapshot{
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Done"},
			{ID: "p2", State: progress.ProgressStatePending, Label: "Pending item"},
		},
	}.WithDocumentVersion(1)}
	state := stubState{
		state: surface.ImplementSessionState{
			ProgressOpenCount: 1,
		},
		progress: progressStore,
	}
	svc := New(store, nil, policy, nil, nil, state, nil, nil, nil, nil, closeoutSvc, nil, nil)
	svc.SetProgress(progressStore)

	history := []api.Message{
		{Role: api.MessageRoleUser, Kind: api.MessageKindHostLoopWake, Content: "worker completed"},
		{Role: api.MessageRoleAssistant, Content: "Final summary."},
	}
	for i := 0; i < synthesisDelayMaxPerPrompt; i++ {
		reject, blocked := svc.BeforeFinish(
			t.Context(), sess, history, "Final summary.", guidance.CloseoutDraft{}, "implement_routing", true, nil, true,
		)
		if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout {
			t.Fatalf("attempt %d: got blocked=%v reject=%v, want %s", i+1, blocked, reject, policycode.ProgressOpenBeforeCloseout)
		}
		if errors.Is(reject, guidance.ErrCloseoutStopped) {
			t.Fatalf("attempt %d: expected normal corrective decision before exhaustion", i+1)
		}
	}
	// Label rewrite alone cannot reset the unchanged blocked state allowance.
	progressStore.snap = progress.Snapshot{
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Done"},
			{ID: "p2", State: progress.ProgressStatePending, Label: "Rewritten label only"},
		},
	}.WithDocumentVersion(2)
	reject, blocked := svc.BeforeFinish(
		t.Context(), sess, history, "Final summary.", guidance.CloseoutDraft{}, "implement_routing", true, nil, true,
	)
	if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("after %d retries on unchanged pending row: got blocked=%v reject=%v, want ErrCloseoutStopped (no waiver)", synthesisDelayMaxPerPrompt, blocked, reject)
	}

	// A substantive change (different pending row ID) starts a fresh allowance.
	progressStore.snap = progress.Snapshot{
		Rows: []progress.Row{
			{ID: "p1", State: progress.ProgressStateDone, Label: "Done"},
			{ID: "p3", State: progress.ProgressStatePending, Label: "Newly added item"},
		},
	}.WithDocumentVersion(3)
	for i := 0; i < synthesisDelayMaxPerPrompt; i++ {
		reject, blocked = svc.BeforeFinish(
			t.Context(), sess, history, "Updated checklist summary.", guidance.CloseoutDraft{}, "implement_routing", true, nil, true,
		)
		if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout || errors.Is(reject, guidance.ErrCloseoutStopped) {
			t.Fatalf("substantive checklist change attempt %d: got blocked=%v reject=%v, want normal corrective %s", i+1, blocked, reject, policycode.ProgressOpenBeforeCloseout)
		}
	}
	// Exhausting unchanged p3 must stop continuation before the next user intent.
	reject, blocked = svc.BeforeFinish(
		t.Context(), sess, history, "Updated checklist summary.", guidance.CloseoutDraft{}, "implement_routing", true, nil, true,
	)
	if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("exhausted p3: got blocked=%v reject=%v, want ErrCloseoutStopped", blocked, reject)
	}

	// A new user intent resets the exhausted cycle allowance.
	closeoutSvc.BeginPrompt(t.Context(), sess, promptinput.Input{TurnKind: turnkind.User, Text: "next user prompt"})
	reject, blocked = svc.BeforeFinish(
		t.Context(), sess, history, "Next turn summary.", guidance.CloseoutDraft{}, "implement_routing", true, nil, true,
	)
	if !blocked || reject == nil || reject.Code() != policycode.ProgressOpenBeforeCloseout || errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("new user intent: got blocked=%v reject=%v, want normal corrective %s", blocked, reject, policycode.ProgressOpenBeforeCloseout)
	}
}

type stubPlanCloseout struct {
	verdict workerplan.CloseoutVerdict
	err     error
}

func (s stubPlanCloseout) CheckSessionCloseout(context.Context, string) (workerplan.CloseoutVerdict, error) {
	return s.verdict, s.err
}

type stubWorkspace struct{ path string }

func (w stubWorkspace) ActivePath(context.Context, *api.Session) (string, error) { return w.path, nil }
func (w stubWorkspace) SettingsPath(context.Context, *api.Session) (string, error) {
	return w.path, nil
}
func (w stubWorkspace) RootCount(context.Context, *api.Session) (int, error) { return 1, nil }
func (w stubWorkspace) SettingsRoots(context.Context, *api.Session) ([]string, error) {
	return []string{w.path}, nil
}
func (w stubWorkspace) DatabaseFrame(context.Context, *api.Session, string) (*workspace.Frame, error) {
	return nil, nil
}

func TestPlanCloseoutBlocksUnmetCriteriaAndAssertCompletion(t *testing.T) {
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

	sess := &api.Session{ID: "coord-plan", ProjectID: "proj-1", Posture: api.SessionPostureBuild}
	store := stubSessions{sess: sess}
	state := stubState{state: surface.ImplementSessionState{}}
	svc := New(store, nil, policy, nil, nil, state, nil, stubWorkspace{path: "/tmp/ws"}, nil, nil, closeouts.New(store), nil, nil)

	svc.SetPlanCloseout(stubPlanCloseout{verdict: workerplan.CloseoutVerdict{OK: true}})
	if reject, blocked := svc.PlanCloseout(t.Context(), sess, true, true); blocked || reject != nil {
		t.Fatalf("ok closeout blocked: %v", reject)
	}
	testutil.FailErr(t, "assert completion ok", svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary))

	svc.SetPlanCloseout(stubPlanCloseout{verdict: workerplan.CloseoutVerdict{
		Code:     policycode.CoordinatorCriteriaUnmet.String(),
		Gap:      workerplan.GapCriteriaUnmet,
		Worker:   "api-builder",
		LegID:    "leg-1",
		ResultID: "res-1",
		Unmet:    []string{"test:pass:go test ./..."},
		Outcomes: []workerrecords.CriterionOutcome{{Criterion: "test:pass:go test ./...", Detail: "run_missing"}},
	}})
	reject, blocked := svc.PlanCloseout(t.Context(), sess, true, false)
	if !blocked || reject == nil || reject.Code().String() != policycode.CoordinatorCriteriaUnmet.String() || !errors.Is(reject, guidance.ErrCloseoutStopped) {
		t.Fatalf("unmet criteria was not blocked: blocked=%v reject=%v", blocked, reject)
	}
	if err := svc.AssertCompletion(t.Context(), sess, promptresult.CompletionBarrierOrdinary); err == nil {
		t.Fatal("AssertCompletion accepted unmet criteria")
	}

	wantErr := errors.New("closeout store offline")
	svc.SetPlanCloseout(stubPlanCloseout{err: wantErr})
	reject, blocked = svc.PlanCloseout(t.Context(), sess, true, true)
	if !blocked || reject == nil || !errors.Is(reject, wantErr) {
		t.Fatalf("closeout error not surfaced: blocked=%v reject=%v", blocked, reject)
	}
}
