package lifecycle_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions/conditionstest"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// Ambient implement@ survives the post-create reconcile, so the first user
// prompt is stamped with its workflow_run_id.
func TestReconcileOrphanedRunsSkipsAmbientSessionCreate(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	mgr.Recovery.Busy = func(context.Context, string) bool { return false }

	bundledDir := filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "workflows")
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	ambient, err := mgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient", err)

	testutil.FailErr(t, "reconcile", mgr.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))

	got, err := mgr.Store.Runs.Get(ctx, ambient.ID)
	testutil.FailErr(t, "get ambient", err)
	if got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("ambient status = %q want running (must not interrupt session_create attach)", got.Status)
	}
	active, err := mgr.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "ActiveBySession", err)
	if active == nil || active.ID != ambient.ID {
		t.Fatalf("active run = %v want ambient %q", active, ambient.ID)
	}

	testutil.FailErr(t, "StampAndAppendMessages", mgr.Transcript.StampAndAppendMessages(ctx, sess.ID, api.Message{
		Role:    api.MessageRoleUser,
		Content: "Tell me about this repo",
	}))
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleUser && msg.Content == "Tell me about this repo" {
			if msg.WorkflowRunID != ambient.ID {
				t.Fatalf("user workflow_run_id = %q want ambient %q", msg.WorkflowRunID, ambient.ID)
			}
			return
		}
	}
	t.Fatal("expected stamped user message")
}

// Child implement@ shares attach policy session_create but is not the ambient
// root, so orphan reconcile interrupts it.
func TestReconcileOrphanedRunsInterruptsChildImplement(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	mgr.Recovery.Busy = func(context.Context, string) bool { return false }

	bundledDir := filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "workflows")
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	ambient, err := mgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient", err)

	// An orphaned child under a paused parent, without the full invoke path.
	now := ambient.UpdatedAt
	ambient.Status = api.WorkflowRunStatusPausedOnChild
	ambient.CompletedAt = nil
	ambient.UpdatedAt = now
	testutil.FailErr(t, "pause ambient parent", mgr.Store.State.Update(ctx, ambient))

	parentID := ambient.ID
	child := &api.WorkflowRun{
		ID:              "run-child-impl",
		SessionID:       sess.ID,
		WorkflowID:      ref.ID,
		WorkflowVersion: ref.Version,
		AttachPolicy:    string(workflowdef.AttachPolicySessionCreate),
		ParentRunID:     &parentID,
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    "boot",
	}
	testutil.FailErr(t, "create child", mgr.Store.State.CreateState(ctx, child, sess.WorkspacePath, nil))
	testutil.FailErr(t, "reconcile", mgr.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))

	gotChild, err := mgr.Store.Runs.Get(ctx, child.ID)
	testutil.FailErr(t, "get child", err)
	if gotChild.Status != api.WorkflowRunStatusInterrupted {
		t.Fatalf("child status = %q want interrupted", gotChild.Status)
	}
	gotAmbient, err := mgr.Store.Runs.Get(ctx, ambient.ID)
	testutil.FailErr(t, "get ambient", err)
	if gotAmbient.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("ambient parent status = %q want running after interrupted child", gotAmbient.Status)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, ambient.ID)
	testutil.FailErr(t, "load resumed parent vars", err)
	childRun, _ := vars["child_run"].(map[string]any)
	if childRun["status"] != string(api.WorkflowRunStatusInterrupted) {
		t.Fatalf("child_run vars = %+v want interrupted", childRun)
	}
}

// A chat without a turn since the start is no sign that its run is over: a
// worker of the run may be at work, wait, or be resumed.
func TestARunKeepsGoingWhileAWorkerOfItIsUnsettled(t *testing.T) {
	for _, status := range api.AllWorkerStatusValues() {
		t.Run(string(status), func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			mgr, _, blueprints, _ := testManagerOn(t, sqlDB)
			setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
			ctx := t.Context()
			run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
				WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
			})
			testutil.FailErr(t, "start plan", err)
			testdbseed.InsertWorkerJob(t, sqlDB, "worker-1", "worker-chat")
			_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET workflow_run_id = ?, status = ? WHERE id = 'worker-1'`, run.ID, status)
			testutil.FailErr(t, "bind the worker to the run", err)
			mgr.Recovery.Busy = func(context.Context, string) bool { return false }

			mgr.Recovery.Before = time.Now().UTC()
			testutil.FailErr(t, "reconcile", mgr.Recovery.ReconcileOrphanedRuns(ctx, run.SessionID))

			got, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run", err)
			want := api.WorkflowRunStatusInterrupted
			if status.IsUnsettled() {
				want = api.WorkflowRunStatusRunning
			}
			if got.Status != want {
				t.Fatalf("run status = %q with a %s worker, want %q", got.Status, status, want)
			}
		})
	}
}

func TestReconcileOrphanedRunsPreservesHumanApproval(t *testing.T) {
	mgr, _, blueprintMgr, _ := testManagerWithRegistry(t)
	ctx := context.Background()
	run, err := mgr.Starts.StartHuman(ctx, "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "start plan", err)
	run = completePlanIntakeT(ctx, t, mgr, run)
	run, err = completePlanResearchAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "complete research at depth none", err)
	seedValidPlanContent(t, blueprintMgr, run.BlueprintPath)
	run, err = advancePlanThroughExpand(ctx, mgr, run)
	testutil.FailErr(t, "advance through expand", err)
	run, err = completePlanReviewAtDepthNone(ctx, mgr, run)
	testutil.FailErr(t, "skip review", err)
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}
	mgr.Recovery.Busy = func(context.Context, string) bool { return false }

	// Model the next sidecar boot after the approval bar was already present.
	mgr.Recovery.Before = time.Now().UTC()
	testutil.FailErr(t, "reconcile", mgr.Recovery.ReconcileOrphanedRuns(ctx, run.SessionID))
	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	if got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status = %q want running while approval is pending", got.Status)
	}
}
