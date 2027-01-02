package workflows

import (
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type toggleLoopLimits struct{ enabled atomic.Bool }

func (l *toggleLoopLimits) SessionLimits(string) settings.SessionLimits {
	limits := settings.DefaultSessionLimits()
	enabled := l.enabled.Load()
	limits.CoordinatorLoop = &enabled
	return limits
}

func TestRecoverOpenRunsDoesNotWakeUnchangedRunningRun(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
	limits := &toggleLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "startup-no-wake")
	projectID := uuid.NewString()
	h.AttachProjectRoot(t, projectID, dir)
	sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session", err)

	// Start a shipped catalog workflow while the loop is off so it sits running
	// with no turn, matching a persisted running run on app restart.
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "no turn yet",
	})
	testutil.FailErr(t, "start run", err)
	if run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run status = %q, want running", run.Status)
	}
	wakesBefore := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	reqsBefore := len(h.Recording.AllRequests())

	// Enable the coordinator loop (as on app startup) and run RecoverOpenRuns.
	limits.enabled.Store(true)
	testutil.FailErr(t, "RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if reqs := len(h.Recording.AllRequests()); reqs != reqsBefore {
		t.Fatalf("model requests after RecoverOpenRuns = %d (before %d), want no new request", reqs, reqsBefore)
	}
	wakesAfter := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	if wakesAfter != wakesBefore {
		t.Fatalf("session wakes after RecoverOpenRuns = %d (before %d), want no new wake", wakesAfter, wakesBefore)
	}
}

func TestWorkflowStartWakeCountsHumanVsCoordinator(t *testing.T) {
	t.Run("human_start_wakes_once", func(t *testing.T) {
		h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
		limits := &toggleLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		dir := h.ProjectDir(t, "human-start-wake")
		projectID := uuid.NewString()
		h.AttachProjectRoot(t, projectID, dir)
		sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
		testutil.FailErr(t, "create session", err)

		_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "start from human",
		})
		testutil.FailErr(t, "StartHuman", err)

		_, err = h.Recording.AwaitRequest(t.Context(), 0)
		testutil.FailErr(t, "await model request", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		if len(wakes) != 1 {
			t.Fatalf("human start wakes = %d (%+v), want 1", len(wakes), wakes)
		}
		if reqs := h.Recording.AllRequests(); len(reqs) == 0 {
			t.Fatalf("human start model requests = 0, want at least 1")
		}
	})

	t.Run("non_human_start_wakes_zero", func(t *testing.T) {
		h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
		limits := &toggleLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, t.Context())
		dir := h.ProjectDir(t, "coord-start-no-wake")
		projectID := uuid.NewString()
		h.AttachProjectRoot(t, projectID, dir)
		sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
		testutil.FailErr(t, "create session", err)

		// Ambient/coordinator start sets wake=false on ActivateInitial.
		ambientCtx := hostctx.WithAmbientAttach(ctx)
		run, err := h.Workflows.Manager.Starts.Start(ambientCtx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "start without wake",
		})
		testutil.FailErr(t, "Start without wake", err)
		manifest, err := h.Workflows.Manager.Resolver.ForRun(ctx, run)
		testutil.FailErr(t, "resolve manifest", err)
		_, err = h.Workflows.Manager.Phases.ActivateInitial(ctx, run, workflowdef.Manifest(manifest), dir, false, nil)
		testutil.FailErr(t, "ActivateInitial wake=false", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		if len(wakes) != 0 {
			t.Fatalf("non-human start wakes = %d (%+v), want 0", len(wakes), wakes)
		}
		if reqs := h.Recording.AllRequests(); len(reqs) != 0 {
			t.Fatalf("non-human start model requests = %d, want 0", len(reqs))
		}
	})
}

func TestRestartOpenChatKeepsRunningWorkflowsAndContinues(t *testing.T) {
	storeDir := t.TempDir()
	h := wiring.BuildForTestAt(t, storeDir, wiring.WithRecordingLLM(), wiring.WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "restart-keep-running")
	projectID := uuid.NewString()
	h.AttachProjectRoot(t, projectID, dir)

	sessWorker, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session with waiting worker", err)
	runWorker, err := h.Workflows.Manager.Starts.StartHuman(ctx, sessWorker.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "plan with waiting worker",
	})
	testutil.FailErr(t, "start run with waiting worker", err)
	testutil.FailErr(t, "ack worker run wake", h.Workflows.Manager.Children.AcknowledgePhaseEntry(ctx, runWorker.ID, 1, runWorker.CurrentPhase))

	// Put a real worker job into waiting status for runWorker.
	jobID, err := h.Workers.Queue.EnqueueWithProjectID(ctx, projectID, api.WorkerTask{
		ID:              uuid.NewString(),
		Label:           "inspect repository layout",
		Brief:           "inspect repository layout",
		ParentSessionID: sessWorker.ID,
		WorkflowRunID:   runWorker.ID,
		AgentType:       "repo_researcher",
		WorkerName:      "reader-1",
		Prompt:          "inspect repository layout",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker task", err)
	claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID:       projectID,
		ExecutionTarget: api.ExecutionTargetLocal,
		ClaimedBy:       "restart-test",
	})
	testutil.FailErr(t, "claim worker task", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed = %+v, want job %s", claimed, jobID)
	}
	parked, err := h.Workers.Queue.Park(ctx, claimed)
	testutil.FailErr(t, "park worker task", err)
	if !parked {
		t.Fatal("expected worker task to park into waiting status")
	}
	if task, ok := h.Workers.Tasks.Get(jobID); !ok || task.Status != api.WorkerStatusWaiting {
		t.Fatalf("worker task = %+v (ok=%v), want waiting", task, ok)
	}

	// Second session: running workflow with nothing open (no workers, no asks, no approvals).
	sessIdle, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session with nothing open", err)
	runIdle, err := h.Workflows.Manager.Starts.StartHuman(ctx, sessIdle.ID, api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "plan with nothing open",
	})
	testutil.FailErr(t, "start run with nothing open", err)
	testutil.FailErr(t, "ack idle run wake", h.Workflows.Manager.Children.AcknowledgePhaseEntry(ctx, runIdle.ID, 1, runIdle.CurrentPhase))

	testutil.FailErr(t, "close before restart", h.Close())

	// Restart against the same durable store.
	after := wiring.BuildForTestAt(t, storeDir, wiring.WithRecordingLLM(), wiring.WithoutCoordinatorLoop())
	afterCtx := after.OwnerCtx(t, t.Context())
	testutil.FailErr(t, "RecoverOpenRuns after restart", after.Workflows.Manager.Children.RecoverOpenRuns(afterCtx))

	for _, tc := range []struct {
		name      string
		sessionID string
		runID     string
	}{
		{"waiting_worker", sessWorker.ID, runWorker.ID},
		{"nothing_open", sessIdle.ID, runIdle.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Opening the chat must not interrupt the running workflow.
			_, err := after.Sessions.Manager.Runner.Transcript.GetTranscriptPage(afterCtx, tc.sessionID, api.TranscriptPageQuery{})
			testutil.FailErr(t, "GetTranscriptPage after restart", err)
			err = after.Sessions.Manager.Runner.Transcript.ReadWholeTranscript(afterCtx, tc.sessionID, func(api.SessionTranscriptPage) error { return nil })
			testutil.FailErr(t, "ReadWholeTranscript after restart", err)

			got, err := after.Workflows.Manager.Store.Runs.Get(afterCtx, tc.runID)
			testutil.FailErr(t, "reload run after opening chat", err)
			if got.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("run status after restart + open chat = %q, want running", got.Status)
			}

			// A new message goes on with the active workflow.
			reqsBefore := len(after.Recording.AllRequests())
			row, _, err := after.Sessions.Manager.Submissions.AdmitPrompt(afterCtx, tc.sessionID, uuid.NewString(), "continue with the plan", promptinput.Input{
				TurnKind: turnkind.User,
				Text:     "continue with the plan",
			})
			testutil.FailErr(t, "admit follow-up message", err)
			_, err = after.Sessions.Manager.Submissions.RunPromptSubmission(afterCtx, row.ID)
			testutil.FailErr(t, "run follow-up message", err)
			if tc.name == "waiting_worker" {
				// While a worker is waiting, a new message queues until the person sends it now.
				draft := after.Sessions.Manager.Chats.Drafts.Snapshot(tc.sessionID)
				_, err = after.Sessions.Manager.Chats.Drafts.Send(afterCtx, tc.sessionID, draft.Revision)
				testutil.FailErr(t, "send queued follow-up message", err)
				testutil.FailErr(t, "drain follow-up message", after.Sessions.Manager.Submissions.DrainPromptSubmissions(afterCtx, tc.sessionID))
			}

			sub, err := after.Sessions.Manager.Submissions.GetPromptSubmission(afterCtx, row.ID)
			testutil.FailErr(t, "read follow-up submission", err)
			if sub.Status != store.PromptSubmissionComplete {
				t.Fatalf("follow-up submission status = %q, want complete", sub.Status)
			}
			if reqsAfter := len(after.Recording.AllRequests()); reqsAfter <= reqsBefore {
				t.Fatalf("model requests = %d (before %d), want follow-up turn to reach model", reqsAfter, reqsBefore)
			}
			activeAfter, err := after.Workflows.Manager.Store.Runs.ActiveBySession(afterCtx, tc.sessionID)
			testutil.FailErr(t, "read active run after follow-up message", err)
			if activeAfter == nil || activeAfter.ID != tc.runID || activeAfter.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("active run after follow-up = %+v, want %s running", activeAfter, tc.runID)
			}
			msgs, err := after.Store.Transcript.GetMessages(afterCtx, tc.sessionID)
			testutil.FailErr(t, "read transcript after follow-up", err)
			foundStamped := false
			for _, m := range msgs {
				if m.Role == api.MessageRoleUser && m.Content == "continue with the plan" && m.WorkflowRunID == tc.runID {
					foundStamped = true
					break
				}
			}
			if !foundStamped {
				t.Fatalf("follow-up user message was not stamped with active workflow run %s", tc.runID)
			}
		})
	}
}
