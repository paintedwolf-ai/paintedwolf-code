package session

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerEventBoard struct{ projectID string }

func (b *workerEventBoard) BuildView(_ context.Context, projectID, _, sessionID string, level api.BoardDetailLevel) (api.BoardView, error) {
	b.projectID = projectID
	return api.BoardView{SessionID: sessionID, DetailLevel: level}, nil
}

func TestWorkerWritePublishesBoardByProjectIdentity(t *testing.T) {
	hub := events.NewMemoryHub()
	ch, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: testdbseed.DefaultProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to project events", err)
	defer unsubscribe()
	board := &workerEventBoard{}
	manager := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	manager.SetEventPublisher(&events.Publisher{Hub: hub, Board: board})
	manager.Workers.Workspaces.AfterWorkerWrite(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: testdbseed.DefaultProjectID, HandoffSessionID: "session"}}, "file.go")
	hub.FlushDebounced()
	if board.projectID != testdbseed.DefaultProjectID {
		t.Fatalf("board project = %q", board.projectID)
	}
	select {
	case event := <-ch:
		if event.Scope.ProjectID != testdbseed.DefaultProjectID || event.Topic != api.EventTopicBoard {
			t.Fatalf("board event = %+v", event)
		}
	default:
		t.Fatal("worker write did not refresh its project board")
	}
}

func TestStopWorkerRuntimePreservesParentAndSibling(t *testing.T) {
	mgr, repositories := newTestManager(t)
	parent, err := repositories.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create worker parent", err)
	child, err := repositories.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create target worker", err)
	sibling, err := repositories.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "code-reviewer"})
	testutil.FailErr(t, "create sibling worker", err)
	for _, id := range []string{parent.ID, child.ID, sibling.ID} {
		testutil.FailErr(t, "mark active runtime", repositories.Sessions.SetSessionStatus(t.Context(), id, api.SessionStatusBusy))
	}
	released := []string{}
	testutil.FailErr(t, "register process cleanup", mgr.Resources.RegisterCleanup("fixture-processes", 20, func(_ context.Context, id string) error {
		released = append(released, id)
		return nil
	}))
	if err := mgr.Workers.Cancellations.StopRuntime(t.Context(), parent.ID); err == nil {
		t.Fatal("accepted coordinator as worker")
	}
	if len(released) != 0 {
		t.Fatalf("released parent resources: %v", released)
	}
	testutil.FailErr(t, "stop parked worker resources", mgr.Workers.Cancellations.StopRuntime(t.Context(), child.ID))
	if len(released) != 1 || released[0] != child.ID {
		t.Fatalf("released resources=%v", released)
	}
	for _, id := range []string{parent.ID, child.ID, sibling.ID} {
		got, err := repositories.Sessions.Get(t.Context(), id)
		testutil.FailErr(t, "inspect retained session", err)
		want := api.SessionStatusBusy
		if id == child.ID {
			want = api.SessionStatusIdle
		}
		if got.Status != want {
			t.Fatalf("session=%s status=%s want=%s", id, got.Status, want)
		}
	}
}

func TestWorkflowDeliveryRequiresAcceptedCurrentPhaseCloseout(t *testing.T) {
	for _, tc := range []struct {
		name, run, phase                                                           string
		internal, assembled, draft, sessionScope, toolCall, evidenceOptional, want bool
	}{
		{name: "current", run: "run", phase: "work", want: true},
		{name: "other run", run: "old-run", phase: "work"},
		{name: "earlier phase", run: "run", phase: "boot"},
		{name: "rejected draft", run: "run", phase: "work", internal: true},
		{name: "host grounded closeout", run: "run", phase: "work", assembled: true, want: true},
		{name: "host grounded draft", run: "run", phase: "work", assembled: true, draft: true},
		{name: "session report", run: "run", phase: "work", sessionScope: true},
		{name: "reply with nothing to cite", run: "run", phase: "work", evidenceOptional: true},
		{name: "tool step", run: "run", phase: "work", toolCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, sess, _, repositories := verifyGateHarness(t, "")
			database := repositories.DB()
			testdbseed.InsertSessionWorkflowRun(t, database, "run", sess.ID, "running")
			testdbseed.InsertSessionWorkflowRun(t, database, "old-run", sess.ID, "complete")
			ready, err := mgr.Runner.Transcript.DeliveredWorkflowPhase(t.Context(), sess.ID, "run", "work")
			testutil.FailErr(t, "read initial delivery state", err)
			if ready {
				t.Fatal("empty work phase completed before doing work")
			}
			msg := api.Message{ID: "report", Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport,
				Content: "Delivered, with validation limits.", WorkflowRunID: tc.run,
				Visibility: api.MessageVisibilityTranscript, CompletionReport: &api.CompletionReportMeta{Scope: api.CompletionReportScopePhase, Phase: tc.phase},
			}
			if tc.internal {
				msg.Visibility = api.MessageVisibilityInternal
			}
			if tc.assembled {
				msg.Grounding = &api.CitationGrounding{HostAssembled: true}
			}
			if tc.evidenceOptional {
				msg.Grounding = &api.CitationGrounding{Traced: true, EvidenceOptional: true}
			}
			if tc.draft {
				msg.Kind = api.MessageKindDraft
				msg.CompletionReport = nil
			}
			if tc.sessionScope {
				msg.CompletionReport.Scope = api.CompletionReportScopeSession
			}
			if tc.toolCall {
				msg.DraftStatus = api.DraftStatusStep
				msg.ToolCalls = []api.ToolCall{{ID: "call", Name: "read"}}
			}
			testutil.FailErr(t, "append closeout", repositories.Transcript.AppendMessages(t.Context(), sess.ID, msg))
			ready, err = mgr.Runner.Transcript.DeliveredWorkflowPhase(t.Context(), sess.ID, "run", "work")
			testutil.FailErr(t, "read reported delivery state", err)
			if ready != tc.want {
				t.Fatalf("ready=%v want %v", ready, tc.want)
			}
		})
	}
}

func workflowDomainFixture(v any) *WorkflowDomains {
	d := &WorkflowDomains{}
	d.Runs, _ = v.(WorkflowRuns)
	d.Policy, _ = v.(WorkflowPolicy)
	d.Ambient, _ = v.(WorkflowAmbient)
	d.Blueprints, _ = v.(WorkflowBlueprints)
	d.Batch, _ = v.(WorkflowBatch)
	d.Slash, _ = v.(WorkflowSlash)
	d.Requests, _ = v.(WorkflowRequests)
	d.Feedback, _ = v.(WorkflowFeedback)
	d.Transcript, _ = v.(WorkflowTranscript)
	d.Asks, _ = v.(WorkflowAsks)
	d.Fanout, _ = v.(WorkflowFanout)
	d.Phases, _ = v.(WorkflowPhases)
	d.Reports, _ = v.(WorkflowReports)
	d.Recovery, _ = v.(WorkflowRecovery)
	d.Cleanup, _ = v.(WorkflowCleanup)
	d.Reviews, _ = v.(WorkflowReviews)
	return d
}

type phaseGuardWorkflowView struct {
	stubWorkflowManifest
	state workflowfacts.WorkflowPhaseGuardState
}

func (v phaseGuardWorkflowView) ActivePhaseGuardState(context.Context, string) workflowfacts.WorkflowPhaseGuardState {
	return v.state
}

// AC-COMPAT-09: WORKFLOW_REPORT_PHASE_REQUIRED_BEFORE_CLOSEOUT fires on Markdown.
func TestCloseoutBlocksCompletionReportBeforeReportPhase(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	mgr.SetWorkflowDomains(workflowDomainFixture(phaseGuardWorkflowView{state: workflowfacts.WorkflowPhaseGuardState{
		Phase:                 "ingest",
		ReportCloseoutPending: true,
	}}))

	reject, blocked := mgr.Coordinator.Guards.BeforeReportPhase(
		context.Background(), sess, phaseGuardDraft("Done."), "implement_synthesis", true,
	)
	if !blocked {
		t.Fatal("expected completion report to be blocked before report phase")
	}
	if body := reject.Error(); !strings.Contains(body, "WORKFLOW_REPORT_PHASE_REQUIRED_BEFORE_CLOSEOUT") || !strings.Contains(body, "ingest") {
		t.Fatalf("reject = %q", body)
	}
}

func TestCloseoutPhaseGuardAllowsInterimProseAndReportPhase(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	mgr.SetWorkflowDomains(workflowDomainFixture(phaseGuardWorkflowView{state: workflowfacts.WorkflowPhaseGuardState{
		Phase:                 "ingest",
		ReportCloseoutPending: true,
	}}))
	if _, blocked := mgr.Coordinator.Guards.BeforeReportPhase(
		context.Background(), sess, guidance.CloseoutDraft{}, "implement_synthesis", true,
	); blocked {
		t.Fatal("a draft with no answer is no completion report")
	}
	// D3: the honest blocked report is the working escape.
	if _, blocked := mgr.Coordinator.Guards.BeforeReportPhase(
		context.Background(), sess, phaseGuardDraft("Done.\n[verify: blocked - The scanner is unavailable]"), "implement_synthesis", true,
	); blocked {
		t.Fatal("a blocked verification must pass")
	}
	if _, blocked := mgr.Coordinator.Guards.BeforeReportPhase(
		context.Background(), sess, phaseGuardDraft("Done.\n[verify: targeted - Ran it]"), "implement_synthesis", true,
	); !blocked {
		t.Fatal("only blocked is the escape")
	}

	mgr.SetWorkflowDomains(workflowDomainFixture(phaseGuardWorkflowView{state: workflowfacts.WorkflowPhaseGuardState{Phase: "report"}}))
	if _, blocked := mgr.Coordinator.Guards.BeforeReportPhase(
		context.Background(), sess, phaseGuardDraft("Done."), "implement_synthesis", true,
	); blocked {
		t.Fatal("report phase must accept the completion report")
	}
}

func TestTaskObservationBlocksPendingPhaseObligation(t *testing.T) {
	sess := &api.Session{ID: "session-1", AgentType: "coordinator"}
	gc := oartest.ToolCallContext("task", nil)
	deps := workeradmission.WorkerCycleGuardDeps{PhaseGuardState: func(context.Context, string) workflowfacts.WorkflowPhaseGuardState {
		return workflowfacts.WorkflowPhaseGuardState{
			Phase: "ingest", PhaseObligationPending: true, PendingObligationKinds: []string{"scan"},
		}
	}}
	if err := workeradmission.ObserveTaskDispatch(context.Background(), deps, sess, workeradmission.TaskIdentity{}, gc); err != nil {
		t.Fatalf("workeradmission.ObserveTaskDispatch: %v", err)
	}
	if !gc.Workflow.PhaseObligationPending || gc.Workflow.PhaseObligationKinds != "scan" {
		t.Fatal("phase obligation facts were not published")
	}
	if _, ok := gc.RejectData["WORKFLOW_OBLIGATION_PENDING"]; !ok {
		t.Fatalf("reject data = %#v", gc.RejectData)
	}
}

func TestTaskPolicyRejectsPendingPhaseObligation(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	deps := workeradmission.WorkerCycleGuardDeps{PhaseGuardState: func(context.Context, string) workflowfacts.WorkflowPhaseGuardState {
		return workflowfacts.WorkflowPhaseGuardState{
			Phase: "ingest", PhaseObligationPending: true, PendingObligationKinds: []string{"scan"},
		}
	}}
	reject, blocked, err := mgr.ToolPolicy.Block(
		context.Background(), oar.AnchorCoordinatorPreInvoke, sess, "task",
		map[string]any{"agent_type": "security-reviewer"},
		func(gc *oar.GuardContext) error {
			return workeradmission.ObserveTaskDispatch(context.Background(), deps, sess, workeradmission.TaskIdentity{}, gc)
		},
	)
	if err != nil {
		t.Fatalf("tryOARBlock: %v", err)
	}
	if !blocked || reject == nil {
		t.Fatal("expected OAR to reject task while a phase obligation is pending")
	}
	if body := reject.Error(); !strings.Contains(body, "WORKFLOW_OBLIGATION_PENDING") || !strings.Contains(body, "host obligations (scan)") {
		t.Fatalf("reject = %q", body)
	}
}

func TestBeforeToolResolvesTaskIdentityAndRendersRejects(t *testing.T) {
	ctx := context.Background()
	mgr, sess, _ := newSynthesisDelayManager(t)
	progresstest.SeedRows(t, mgr.RewindRuntime.Progress, sess.ID, progress.RowSpec{Label: "active item"})

	resolver := workeradmission.TaskIdentityResolver{
		WorkflowWork: func(_ context.Context, _, workID string) (spawn.WorkflowWork, bool, error) {
			if workID == "work-err" {
				return spawn.WorkflowWork{}, false, errors.New("workflow lookup failed")
			}
			if workID == "work-planned" {
				return spawn.WorkflowWork{
					RunID:     "run-1",
					Phase:     "build",
					AgentType: "path-explorer",
					Scope:     &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"**"}},
					Charter:   &api.WorkerTaskCharter{Goal: "Read", DoneWhen: []string{"Read the notes"}},
				}, true, nil
			}
			return spawn.WorkflowWork{}, false, nil
		},
	}
	mgr.Coordinator.Guards.SetTaskIdentityResolver(resolver)

	// 1. Valid planned leg resolution through BeforeTool.
	if _, skip, err := mgr.Coordinator.Guards.BeforeTool(ctx, sess, nil, "task", map[string]any{"workflow_work_id": "work-planned"}); err != nil || skip {
		t.Fatalf("planned leg BeforeTool: skip=%v err=%v", skip, err)
	}
	// 2. Non-ToolReject error from resolver (WorkflowWork error, bad scope).
	for _, badArgs := range []map[string]any{
		{"workflow_work_id": "work-err", "agent_type": "path-explorer"},
		{"agent_type": "path-explorer", "scope": "not-an-object"},
	} {
		if _, _, err := mgr.Coordinator.Guards.BeforeTool(ctx, sess, nil, "task", badArgs); err == nil {
			t.Fatalf("expected error for args %#v", badArgs)
		}
	}
	// 3. Structured ToolRejects rendered via fallback formatter and via OAR BlockPlane.
	for _, rejectArgs := range []map[string]any{
		{},
		{"agent_type": "unknown-agent-profile"},
	} {
		if _, _, err := mgr.Coordinator.Guards.BeforeTool(ctx, sess, nil, "task", rejectArgs); err == nil {
			t.Fatalf("expected structured reject for args %#v", rejectArgs)
		}
	}
}

func TestHelperBackgroundHTTPServer(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_SERVER") != "1" {
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(2)
	}
	fmt.Fprintf(os.Stdout, "LISTENING=http://%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		msg := "SERVED:" + r.URL.RawQuery
		fmt.Fprintln(os.Stdout, msg)
		_ = os.Stdout.Sync()
		_, _ = io.WriteString(w, msg)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	_ = srv.Serve(ln)
	os.Exit(0)
}

func TestStopAndDeleteLifecycleForBackgroundAndAwaitedCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := t.Context()
	mgr, st := newTestManager(t)
	completed := make(chan bgprocess.Completion, 16)
	outputChanged := make(chan struct{}, 1)
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(cctx context.Context, c bgprocess.Completion) {
			mgr.Processes.HandleCommandCompletion(cctx, c)
			completed <- c
		},
	})
	reg.Output.SetWatchOutputHook(ctx, func(context.Context, string, string) {
		select {
		case outputChanged <- struct{}{}:
		default:
		}
	})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(reg)

	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)

	exe, err := os.Executable()
	testutil.FailErr(t, "executable", err)
	runner := hostcmd.NewRunner()
	serverDir := t.TempDir()

	serverHandle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: parent.ID, ProjectID: parent.ProjectID, Runner: runner, Mode: bgprocess.JobModeBackground,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("background http server test"),
			ProjectDir: serverDir,
			IOParams:   hostcmd.IOParams{InlineEnv: map[string]string{"GO_WANT_HELPER_SERVER": "1"}},
			Stages:     []exec.Stage{{Name: exe, Args: []string{"-test.run=^TestHelperBackgroundHTTPServer$"}}},
		},
	})
	testutil.FailErr(t, "start background server", err)

	listenURL := awaitFixtureHTTPOutput(t, reg, outputChanged, parent.ID, serverHandle, "LISTENING=")
	if listenURL == "" {
		t.Fatal("background HTTP server reported an empty listening address")
	}

	// Simulate a subsequent turn with an unpromoted awaited command, then abort the turn.
	testutil.FailErr(t, "mark parent busy", st.Sessions.SetSessionStatus(ctx, parent.ID, api.SessionStatusBusy))
	awaitedHandle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: parent.ID, ProjectID: parent.ProjectID, Runner: runner, Mode: bgprocess.JobModeAwaited,
		OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("awaited sleep test"),
			ProjectDir: serverDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start awaited command", err)

	testutil.FailErr(t, "abort parent turn", mgr.Stops.Abort(ctx, parent.ID, "user stopped"))

	if _, err := reg.Snapshot(ctx, parent.ID, awaitedHandle, 0); err == nil {
		t.Fatal("expected unpromoted awaited command to be stopped and discarded on abort")
	}
	active := reg.ActiveJobs(parent.ID)
	if len(active) != 1 || active[0].Handle != serverHandle {
		t.Fatalf("active jobs after abort = %+v, want [%s]", active, serverHandle)
	}

	// Exercise the surviving background server over HTTP and verify new output is captured.
	resp, err := http.Get(listenURL + "/?probe=after-abort")
	testutil.FailErr(t, "GET surviving server after abort", err)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	testutil.FailErr(t, "read response body", err)
	if string(body) != "SERVED:probe=after-abort" {
		t.Fatalf("server response = %q, want SERVED:probe=after-abort", string(body))
	}

	awaitFixtureHTTPOutput(t, reg, outputChanged, parent.ID, serverHandle, "SERVED:probe=after-abort")

	// Verify both worker cancellation and worker completion stop worker background commands.
	cancelWorker, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create cancel worker", err)
	completeWorker, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create complete worker", err)

	cancelWorkerHandle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: cancelWorker.ID, RootSessionID: parent.ID, ProjectID: parent.ProjectID,
		Runner: runner, Mode: bgprocess.JobModeBackground, OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("worker cancel bg"),
			ProjectDir: serverDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start cancel-worker bg", err)

	completeWorkerHandle, err := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: completeWorker.ID, RootSessionID: parent.ID, ProjectID: parent.ProjectID,
		Runner: runner, Mode: bgprocess.JobModeBackground, OriginTool: "command",
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("worker complete bg"),
			ProjectDir: serverDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start complete-worker bg", err)

	testutil.FailErr(t, "cancel worker runtime", mgr.Workers.Cancellations.StopRuntime(ctx, cancelWorker.ID))
	if reg.HasRunning(cancelWorker.ID) {
		t.Fatalf("cancelled worker still has running background command %s", cancelWorkerHandle)
	}

	testutil.FailErr(t, "reset completed worker runtime",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), completeWorker.ID))
	if reg.HasRunning(completeWorker.ID) {
		t.Fatalf("completed worker still has running background command %s", completeWorkerHandle)
	}

	// Parent server must still be running after worker cancellation and completion.
	if !reg.HasRunning(parent.ID) {
		t.Fatal("parent background server died during worker teardown")
	}

	// Deleting the chat stops its background server with chat_deleted.
	testutil.FailErr(t, "delete parent chat", mgr.Chats.Delete(ctx, parent.ID))
	if reg.HasRunning(parent.ID) {
		t.Fatal("parent background server survived chat deletion")
	}
	select {
	case completion := <-completed:
		t.Fatalf("retired session process published a new completion: %+v", completion)
	default:
	}
}

func TestWorkerRoundBoundariesReleaseBackgroundProcessesAcrossRounds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	ctx := t.Context()
	mgr, st := newTestManager(t)
	reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(cctx context.Context, c bgprocess.Completion) {
			mgr.Processes.HandleCommandCompletion(cctx, c)
		},
	})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(reg)

	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	child, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker child session", err)

	runner := hostcmd.NewRunner()
	workDir := t.TempDir()
	startBG := func(label string) string {
		t.Helper()
		h, startErr := reg.StartPipeline(ctx, bgprocess.PipelineSpec{
			SessionID: child.ID, RootSessionID: parent.ID, ProjectID: parent.ProjectID,
			Runner: runner, Mode: bgprocess.JobModeBackground, OriginTool: "command",
			Request: hostcmd.Request{
				Launch:     exec.HostLaunch(label),
				ProjectDir: workDir,
				Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
			},
		})
		testutil.FailErr(t, "start "+label, startErr)
		return h
	}

	// Round 1: start a background process, end the round -> stopped.
	h1 := startBG("round 1 bg")
	testutil.FailErr(t, "reset after round 1",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("round 1 bg process %s still running after round 1 reset", h1)
	}

	// Round 2: start another background process, end the round -> stopped.
	h2 := startBG("round 2 bg")
	testutil.FailErr(t, "reset after round 2",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("round 2 bg process %s still running after round 2 reset", h2)
	}

	// Round 3: child scope is still open and can start a background process.
	h3 := startBG("round 3 bg")
	if !reg.HasRunning(child.ID) {
		t.Fatalf("round 3 bg process %s not running", h3)
	}

	// Suspend for a decision (resets runtime), then resume and start another process, then end round.
	testutil.FailErr(t, "reset on decision suspend",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("round 3 bg process %s survived decision suspend reset", h3)
	}
	hResumed := startBG("resumed after decision bg")
	testutil.FailErr(t, "reset after resumed round",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("resumed bg process %s survived round reset", hResumed)
	}

	// Stop the worker (StopRuntime), then restart in a new round and end it.
	hBeforeStop := startBG("before stop bg")
	testutil.FailErr(t, "stop worker runtime", mgr.Workers.Cancellations.StopRuntime(ctx, child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("bg process %s survived StopRuntime", hBeforeStop)
	}
	hAfterStop := startBG("after stop restart bg")
	testutil.FailErr(t, "reset after restarted round",
		mgr.Chats.ResetRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("restarted bg process %s survived round reset", hAfterStop)
	}

	// Deleting the parent session still disposes and closes the scope permanently,
	// and disposing the child scope closes it permanently.
	hBeforeDelete := startBG("before delete bg")
	testutil.FailErr(t, "dispose child session", mgr.Chats.DisposeRuntime(bgprocess.WithTerminationReason(ctx, bgprocess.TerminationChatDeleted), child.ID))
	if reg.HasRunning(child.ID) {
		t.Fatalf("bg process %s survived child scope disposal", hBeforeDelete)
	}
	if err := mgr.Resources.Registry.Track(resourcelifecycle.SessionScope(child.ID), "post-dispose", 10, func(context.Context, resourcelifecycle.Scope) error { return nil }); err == nil {
		t.Fatal("Track succeeded on disposed child scope")
	}
	testutil.FailErr(t, "delete parent session", mgr.Chats.Delete(ctx, parent.ID))
}

func awaitFixtureHTTPOutput(t *testing.T, reg *bgprocess.Registry, changed <-chan struct{}, sessionID, handle, prefix string) string {
	t.Helper()
	for {
		raw, err := reg.Output.ReadRawOutput(sessionID, handle, 0)
		testutil.FailErr(t, "read background HTTP server output", err)
		var b strings.Builder
		for _, ch := range raw.Output.Chunks {
			b.WriteString(ch.Text)
		}
		text := b.String()
		if end := strings.LastIndexByte(text, '\n'); end >= 0 {
			for line := range strings.SplitSeq(text[:end], "\n") {
				if value, ok := strings.CutPrefix(line, prefix); ok {
					return strings.TrimSpace(value)
				}
			}
		}
		if raw.Output.ExitCode != nil {
			t.Fatalf("background HTTP server exited %d before reporting %q (failure %v): %q", *raw.Output.ExitCode, prefix, raw.Failure, text)
		}
		testutil.Receive(t, "capture background HTTP server output "+prefix, changed)
	}
}

func phaseGuardDraft(markdown string) guidance.CloseoutDraft {
	return guidance.ParseCloseoutDraft(markdown, citationmd.Options{})
}
