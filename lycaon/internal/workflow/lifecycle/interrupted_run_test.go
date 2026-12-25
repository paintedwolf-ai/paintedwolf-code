package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/pkg/api"
)

// Ambient implement@ survives the post-create reconcile, so the first user
// prompt is stamped with its workflow_run_id.
func TestReconcileOrphanedRunsSkipsAmbientSessionCreate(t *testing.T) {
	mgr, store, _, _ := testManager(t)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	mgr.Recovery.Busy = func(context.Context, string) (bool, error) { return false, nil }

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
	mgr.Recovery.Busy = func(context.Context, string) (bool, error) { return false, nil }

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

// interruptedPlanRun leaves a plan running as an earlier engine would, and
// returns the workflows of the next one.
func interruptedPlanRun(t *testing.T) (*db.Store, *workflow.RunManager, *api.WorkflowRun) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "store.db")
	mgr, _, blueprints, _ := testManagerOn(t, sqlDB)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run, err := mgr.Starts.StartHuman(t.Context(), "sess-1", api.StartWorkflowRunRequest{
		WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "test request",
	})
	testutil.FailErr(t, "start plan", err)
	mgr.Recovery.Busy = func(context.Context, string) (bool, error) { return false, nil }
	mgr.Recovery.Before = time.Now().UTC()
	return sqlDB, mgr, run
}

func requireRunStatus(t *testing.T, mgr *workflow.RunManager, runID string, want api.WorkflowRunStatus) {
	t.Helper()
	got, err := mgr.Store.Runs.Get(t.Context(), runID)
	testutil.FailErr(t, "get run", err)
	if got.Status != want {
		t.Fatalf("run status = %q, want %q", got.Status, want)
	}
}

// A chat without a turn since the start is no sign that its run is over: a
// worker may go on, or its result may still be on its way.
func TestARunKeepsGoingWhileAWorkerOfItIsUnsettled(t *testing.T) {
	for _, status := range api.AllWorkerStatusValues() {
		for _, delivered := range []bool{false, true} {
			if delivered && !status.IsTerminal() {
				continue
			}
			t.Run(fmt.Sprintf("%s, delivered %t", status, delivered), func(t *testing.T) {
				sqlDB, mgr, run := interruptedPlanRun(t)
				testdbseed.InsertWorkerJob(t, sqlDB, "worker-1", "worker-chat")
				_, err := sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = ?, workflow_run_id = ?, status = ? WHERE id = 'worker-1'`,
					run.SessionID, run.ID, status)
				testutil.FailErr(t, "bind the worker to the run", err)
				if delivered {
					_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at) VALUES ('worker-1', '2026-01-02T03:04:05Z')`)
					testutil.FailErr(t, "deliver the result", err)
				}
				testutil.FailErr(t, "settle interrupted runs", mgr.Recovery.SettleInterruptedRuns(t.Context()))
				want := api.WorkflowRunStatusRunning
				if delivered {
					want = api.WorkflowRunStatusInterrupted
				}
				requireRunStatus(t, mgr, run.ID, want)
			})
		}
	}
}

// Everything else that can still carry a run on keeps it, and it ends once
// that is gone.
func TestARunKeepsGoingWhileItsChatHasWorkLeft(t *testing.T) {
	const at = "2026-01-02T03:04:05Z"
	for name, left := range map[string]struct{ insert, settle string }{
		"a wait": {
			insert: `INSERT INTO wait_leases (id, session_id, project_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
				VALUES ('left', ?1, ?2, 'call', 'plan', 'armed', 0, '[]', ?3, ?3)`,
			settle: `UPDATE wait_leases SET status = 'canceled'`,
		},
		"a wait that ended but was not told": {
			insert: `INSERT INTO wait_leases (id, session_id, project_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
				VALUES ('left', ?1, ?2, 'call', 'plan', 'resolved', 0, '[]', ?3, ?3)`,
			settle: `UPDATE wait_leases SET resume_delivered_at = '` + at + `'`,
		},
		"a message": {
			insert: `INSERT INTO prompt_submissions (id, session_id, admission_seq, project_id, input_digest, input_json, status, created_at, origin)
				VALUES ('left', ?1, 1, ?2, '', '{}', 'queued', ?3, 'loop_wake')`,
			settle: `UPDATE prompt_submissions SET status = 'complete'`,
		},
		"an approval": {
			insert: `INSERT INTO checkpoints (id, session_id, project_id, kind, status, created_at)
				VALUES ('left', ?1, ?2, 'tool_approval', 'pending', ?3)`,
			settle: `UPDATE checkpoints SET status = 'expired', resolved_at = '` + at + `'`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			sqlDB, mgr, run := interruptedPlanRun(t)
			_, err := sqlDB.ExecContext(t.Context(), left.insert, run.SessionID, testdbseed.DefaultProjectID, at)
			testutil.FailErr(t, "leave work", err)
			testutil.FailErr(t, "settle interrupted runs", mgr.Recovery.SettleInterruptedRuns(t.Context()))
			requireRunStatus(t, mgr, run.ID, api.WorkflowRunStatusRunning)

			_, err = sqlDB.ExecContext(t.Context(), left.settle)
			testutil.FailErr(t, "settle the work", err)
			testutil.FailErr(t, "settle interrupted runs at the next start", mgr.Recovery.SettleInterruptedRuns(t.Context()))
			requireRunStatus(t, mgr, run.ID, api.WorkflowRunStatusInterrupted)
		})
	}
}

// unreadRuns fails one read of the runs, as a busy or damaged store does.
type unreadRuns struct {
	workflowlifecycle.RunReader
	list, left bool
}

func (r *unreadRuns) ListRunning(ctx context.Context) ([]api.WorkflowRun, error) {
	if r.list {
		return nil, errors.New("runs unreadable")
	}
	return r.RunReader.ListRunning(ctx)
}

func (r *unreadRuns) WorkLeft(ctx context.Context, sessionID string) (bool, error) {
	if r.left {
		return false, errors.New("work unreadable")
	}
	return r.RunReader.WorkLeft(ctx, sessionID)
}

// What cannot be read ends no run, and the same engine looks at it again.
func TestAnUnreadRunStaysAndIsJudgedAgain(t *testing.T) {
	for name, unread := range map[string]unreadRuns{"the runs": {list: true}, "what is left": {left: true}} {
		t.Run(name, func(t *testing.T) {
			_, mgr, run := interruptedPlanRun(t)
			readable := mgr.Recovery.Runs
			unread.RunReader = readable
			mgr.Recovery.Runs = &unread
			testutil.FailErr(t, "settle interrupted runs", mgr.Recovery.SettleInterruptedRuns(t.Context()))
			mgr.Recovery.RecheckUndecided(t.Context())
			requireRunStatus(t, mgr, run.ID, api.WorkflowRunStatusRunning)

			mgr.Recovery.Runs = readable
			mgr.Recovery.RecheckUndecided(t.Context())
			requireRunStatus(t, mgr, run.ID, api.WorkflowRunStatusInterrupted)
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
	mgr.Recovery.Busy = func(context.Context, string) (bool, error) { return false, nil }

	// Model the next sidecar boot after the approval bar was already present.
	mgr.Recovery.Before = time.Now().UTC()
	testutil.FailErr(t, "reconcile", mgr.Recovery.ReconcileOrphanedRuns(ctx, run.SessionID))
	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	if got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status = %q want running while approval is pending", got.Status)
	}
}
