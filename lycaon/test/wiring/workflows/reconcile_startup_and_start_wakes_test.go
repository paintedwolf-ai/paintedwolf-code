package workflows

import (
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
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
