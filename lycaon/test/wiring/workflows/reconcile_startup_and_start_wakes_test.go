package workflows

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func wakeCountManifest(id string) workflowdef.Manifest {
	return workflowdef.Manifest{
		ID:      id,
		Version: "1.0.0",
		Name:    "Wake Count Test",
		Phases:  []string{"draft", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "draft",
				ActivityLabel: "Draft",
				OnEnter:       workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
}

func TestRecoverOpenRunsDoesNotWakeUnchangedRunningRun(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
	h.RegisterManifest(wakeCountManifest("startup-no-wake"))
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "startup-no-wake")
	projectID := uuid.NewString()
	h.AttachProjectRoot(t, projectID, dir)
	sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
	testutil.FailErr(t, "create session", err)

	// Start a run without waking the coordinator so it sits running with no turn.
	run, err := h.Workflows.Manager.Starts.Start(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "startup-no-wake", WorkflowVersion: "1.0.0", Request: "no turn yet",
	})
	testutil.FailErr(t, "start run", err)
	if run.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("run status = %q, want running", run.Status)
	}

	testutil.FailErr(t, "RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	if reqs := h.Recording.AllRequests(); len(reqs) != 0 {
		t.Fatalf("model requests after RecoverOpenRuns = %d, want 0", len(reqs))
	}
	wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
	if len(wakes) != 0 {
		t.Fatalf("session wakes after RecoverOpenRuns = %+v, want none", wakes)
	}
}

func TestWorkflowStartWakeCountsHumanVsCoordinator(t *testing.T) {
	t.Run("human_start_wakes_once", func(t *testing.T) {
		h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
		h.RegisterManifest(wakeCountManifest("human-start-wake"))
		ctx := h.OwnerCtx(t, t.Context())
		dir := h.ProjectDir(t, "human-start-wake")
		projectID := uuid.NewString()
		h.AttachProjectRoot(t, projectID, dir)
		sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
		testutil.FailErr(t, "create session", err)

		_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "human-start-wake", WorkflowVersion: "1.0.0", Request: "start from human",
		})
		testutil.FailErr(t, "StartHuman", err)

		_, err = h.Recording.AwaitRequest(t.Context(), 0)
		testutil.FailErr(t, "await model request", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		if len(wakes) != 1 {
			t.Fatalf("human start wakes = %d (%+v), want 1", len(wakes), wakes)
		}
		if reqs := h.Recording.AllRequests(); len(reqs) != 1 {
			t.Fatalf("human start model requests = %d, want 1", len(reqs))
		}
	})

	t.Run("coordinator_start_wakes_zero", func(t *testing.T) {
		h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
		h.RegisterManifest(wakeCountManifest("coord-start-no-wake"))
		ctx := h.OwnerCtx(t, t.Context())
		dir := h.ProjectDir(t, "coord-start-no-wake")
		projectID := uuid.NewString()
		h.AttachProjectRoot(t, projectID, dir)
		sess, err := h.Store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec, ProjectID: projectID}, projectID)
		testutil.FailErr(t, "create session", err)

		_, err = h.Workflows.Manager.Starts.Start(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "coord-start-no-wake", WorkflowVersion: "1.0.0", Request: "start from coordinator",
		})
		testutil.FailErr(t, "Start", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		if len(wakes) != 0 {
			t.Fatalf("coordinator start wakes = %d (%+v), want 0", len(wakes), wakes)
		}
		if reqs := h.Recording.AllRequests(); len(reqs) != 0 {
			t.Fatalf("coordinator start model requests = %d, want 0", len(reqs))
		}
	})
}
