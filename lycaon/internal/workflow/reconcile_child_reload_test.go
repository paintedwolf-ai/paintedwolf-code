package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type failNthGetRun struct {
	runstate.RunsRepository
	targetID  string
	failFrom  int
	failUntil int
	calls     int
	err       error
}

func (f *failNthGetRun) Get(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if id == f.targetID {
		f.calls++
		if f.calls >= f.failFrom && (f.failUntil == 0 || f.calls <= f.failUntil) {
			return nil, f.err
		}
	}
	return f.RunsRepository.Get(ctx, id)
}

func TestRecoverOpenRunsChildFailureReloadDistinguishesTransientFromMissing(t *testing.T) {
	t.Parallel()

	setupParentChild := func(t *testing.T) (context.Context, *RunManager, *runstate.Repository, string, string) {
		t.Helper()
		ctx := t.Context()
		sqlDB := testdbfixture.Open(t, "reconcile_child_reload.db")
		testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
		sessStore := store.NewSQL(sqlDB)
		sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		parentManifest := workflowdef.Manifest{
			ID:       "parent-reload-test",
			Version:  "1.0.0",
			Name:     "Parent Reload Test",
			Phases:   []string{"execute", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID:            "execute",
					ActivityLabel: "Execute",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "missing-child-wf", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		}
		regMap := map[string]workflowdef.Manifest{
			workflowdef.ManifestKey(parentManifest.ID, parentManifest.Version): workflowdef.FinalizeManifest(parentManifest),
		}
		wfStore := testRunStore(t, sqlDB)
		mgr := NewManager(wfStore, sessStore, workflowdef.NewRegistry(regMap), nil)
		setTestRegistry(t, mgr, nil, conditionstest.Dependencies())

		parentID := "parent-reload-1"
		childID := "child-reload-1"
		parent := &api.WorkflowRun{
			ID:              parentID,
			SessionID:       sess.ID,
			WorkflowID:      parentManifest.ID,
			WorkflowVersion: parentManifest.Version,
			Status:          api.WorkflowRunStatusPausedOnChild,
			CurrentPhase:    "execute",
			Revision:        1,
		}
		child := &api.WorkflowRun{
			ID:              childID,
			SessionID:       sess.ID,
			ParentRunID:     &parentID,
			WorkflowID:      "missing-child-wf",
			WorkflowVersion: "1.0.0",
			Status:          api.WorkflowRunStatusRunning,
			CurrentPhase:    "work",
			Revision:        1,
		}
		testutil.FailErr(t, "create parent", wfStore.State.CreateState(ctx, parent, sess.WorkspacePath, SetChildRunIDVar(nil, childID)))
		testutil.FailErr(t, "create child", wfStore.State.CreateState(ctx, child, sess.WorkspacePath, nil))
		return ctx, mgr, wfStore, parentID, childID
	}

	t.Run("transient reload failure preserves parent linkage and retry holds child", func(t *testing.T) {
		t.Parallel()
		ctx, mgr, wfStore, parentID, childID := setupParentChild(t)

		// Calls 1 and 2 load child during reconcilePausedOnChild + reconcileRun(child);
		// call 3 is RecoverOpenRuns's reload of recErr.runID. Fail from call 3 onward.
		origRuns := mgr.Children.Runs
		mgr.Children.Runs = &failNthGetRun{
			RunsRepository: origRuns,
			targetID:       childID,
			failFrom:       3,
			err:            errors.New("transient sqlite busy"),
		}
		testutil.FailErr(t, "RecoverOpenRuns with transient child reload error", mgr.Children.RecoverOpenRuns(ctx))

		parentAfterTransient, err := wfStore.Runs.Get(ctx, parentID)
		testutil.FailErr(t, "get parent after transient reload failure", err)
		if parentAfterTransient.Status != api.WorkflowRunStatusPausedOnChild {
			t.Fatalf("parent status after transient child reload failure = %q, want paused_on_child", parentAfterTransient.Status)
		}

		// Restore readable store and retry recovery: only the child is held; parent stays paused_on_child.
		mgr.Children.Runs = origRuns
		testutil.FailErr(t, "RecoverOpenRuns retry", mgr.Children.RecoverOpenRuns(ctx))

		parentAfterRetry, err := wfStore.Runs.Get(ctx, parentID)
		testutil.FailErr(t, "get parent after retry", err)
		if parentAfterRetry.Status != api.WorkflowRunStatusPausedOnChild {
			t.Fatalf("parent status after retry = %q, want paused_on_child", parentAfterRetry.Status)
		}
		childAfterRetry, err := wfStore.Runs.Get(ctx, childID)
		testutil.FailErr(t, "get child after retry", err)
		if childAfterRetry.Status != api.WorkflowRunStatusPaused || childAfterRetry.PauseReason != PauseReasonRecoveryHeld {
			t.Fatalf("child after retry = (%q, %q), want (paused, %q)", childAfterRetry.Status, childAfterRetry.PauseReason, PauseReasonRecoveryHeld)
		}
	})

	t.Run("confirmed missing child holds parent", func(t *testing.T) {
		t.Parallel()
		ctx, mgr, wfStore, parentID, childID := setupParentChild(t)

		origRuns := mgr.Children.Runs
		mgr.Children.Runs = &failNthGetRun{
			RunsRepository: origRuns,
			targetID:       childID,
			failFrom:       3,
			err:            runstate.ErrNotFound,
		}
		testutil.FailErr(t, "RecoverOpenRuns with confirmed missing child", mgr.Children.RecoverOpenRuns(ctx))

		parentAfter, err := wfStore.Runs.Get(ctx, parentID)
		testutil.FailErr(t, "get parent after missing child", err)
		if parentAfter.Status != api.WorkflowRunStatusPaused || parentAfter.PauseReason != PauseReasonRecoveryHeld {
			t.Fatalf("parent after confirmed missing child = (%q, %q), want (paused, %q)", parentAfter.Status, parentAfter.PauseReason, PauseReasonRecoveryHeld)
		}
	})

	t.Run("transient reload failure that clears on retry holds child in one recovery pass", func(t *testing.T) {
		t.Parallel()
		ctx, mgr, wfStore, parentID, childID := setupParentChild(t)

		// Calls 1 and 2 load child during reconcilePausedOnChild + reconcileRun(child);
		// calls 3..5 fail transiently before storage becomes readable again on call 6.
		mgr.Children.Runs = &failNthGetRun{
			RunsRepository: mgr.Children.Runs,
			targetID:       childID,
			failFrom:       3,
			failUntil:      5,
			err:            errors.New("transient sqlite busy"),
		}
		testutil.FailErr(t, "RecoverOpenRuns with recovering transient child reload error", mgr.Children.RecoverOpenRuns(ctx))

		parentAfter, err := wfStore.Runs.Get(ctx, parentID)
		testutil.FailErr(t, "get parent after single recovery pass", err)
		if parentAfter.Status != api.WorkflowRunStatusPausedOnChild {
			t.Fatalf("parent status = %q, want paused_on_child", parentAfter.Status)
		}
		childAfter, err := wfStore.Runs.Get(ctx, childID)
		testutil.FailErr(t, "get child after single recovery pass", err)
		if childAfter.Status != api.WorkflowRunStatusPaused || childAfter.PauseReason != PauseReasonRecoveryHeld {
			t.Fatalf("child after single recovery pass = (%q, %q), want (paused, %q)", childAfter.Status, childAfter.PauseReason, PauseReasonRecoveryHeld)
		}
	})
}
