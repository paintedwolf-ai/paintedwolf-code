package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFailCommitsStructuredTerminalState(t *testing.T) {
	mgr, sessions, _, projectDir := testManager(t)
	run := &api.WorkflowRun{
		SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.0",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "research",
	}
	testutil.FailErr(t, "create run", runstatetest.Start(t.Context(), mgr.Store, run, projectDir, nil))

	failure := api.WorkflowFailure{
		Code: "TOPOLOGY_STAGE_FAILED", Message: "The workflow topology could not complete.",
		Phase: "research", Stage: "hunt-tests", Retryable: false,
	}
	failed, err := mgr.Controls.Fail(t.Context(), run.ID, failure)
	testutil.FailErr(t, "fail run", err)
	if failed.Status != api.WorkflowRunStatusFailed || !failed.Status.IsTerminal() {
		t.Fatalf("status = %q terminal = %v", failed.Status, failed.Status.IsTerminal())
	}
	if failed.Failure == nil || *failed.Failure != failure {
		t.Fatalf("failure = %+v want %+v", failed.Failure, failure)
	}
	if failed.CompletedAt == nil || failed.EndMessageID == "" {
		t.Fatalf("terminal timestamps/boundary missing: %+v", failed)
	}

	stored, err := mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "reload failed run", err)
	if stored.Failure == nil || *stored.Failure != failure {
		t.Fatalf("stored failure = %+v want %+v", stored.Failure, failure)
	}
	running, err := mgr.Store.Runs.ListRunning(t.Context())
	testutil.FailErr(t, "list running", err)
	if len(running) != 0 {
		t.Fatalf("running runs = %+v", running)
	}
	msgs, err := sessions.Transcript.GetMessages(t.Context(), run.SessionID)
	testutil.FailErr(t, "load failure boundary", err)
	for _, msg := range msgs {
		if msg.WorkflowBoundary != nil && msg.WorkflowBoundary.Event == string(api.WorkflowBoundaryKindFailed) {
			return
		}
	}
	t.Fatal("failed workflow boundary not committed")
}

func TestFailedChildReleasesPausedParent(t *testing.T) {
	mgr, _, _, projectDir := testManager(t)
	parent := &api.WorkflowRun{
		SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.0",
		Status: api.WorkflowRunStatusPausedOnChild, CurrentPhase: "execute",
	}
	testutil.FailErr(t, "create parent", runstatetest.Start(t.Context(), mgr.Store, parent, projectDir, nil))
	child := &api.WorkflowRun{
		SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.0",
		Status: api.WorkflowRunStatusRunning, CurrentPhase: "research", ParentRunID: &parent.ID,
	}
	testutil.FailErr(t, "create child", runstatetest.Start(t.Context(), mgr.Store, child, projectDir, nil))
	testutil.FailErr(t, "bind child_run.id on parent", runstatetest.SaveVars(t.Context(), mgr.Store, parent, projectDir, workflow.SetChildRunIDVar(nil, child.ID)))

	_, err := mgr.Controls.Fail(t.Context(), child.ID, api.WorkflowFailure{
		Code: "TOPOLOGY_STAGE_FAILED", Message: "The workflow topology could not complete.", Stage: "research",
	})
	testutil.FailErr(t, "fail child", err)
	resumed, err := mgr.Store.Runs.Get(t.Context(), parent.ID)
	testutil.FailErr(t, "load parent", err)
	if resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent status = %q want running", resumed.Status)
	}
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), parent.ID)
	testutil.FailErr(t, "load parent vars", err)
	childRun, _ := vars["child_run"].(map[string]any)
	if childRun["status"] != string(api.WorkflowRunStatusFailed) {
		t.Fatalf("child_run vars = %+v", childRun)
	}
}

func TestRecoverTerminalChildrenReleasesPausedParent(t *testing.T) {
	for _, status := range []api.WorkflowRunStatus{api.WorkflowRunStatusFailed, api.WorkflowRunStatusCanceled, api.WorkflowRunStatusInterrupted} {
		t.Run(string(status), func(t *testing.T) {
			mgr, _, _, projectDir := testManager(t)
			parent := &api.WorkflowRun{
				SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.0",
				Status: api.WorkflowRunStatusPausedOnChild, CurrentPhase: "execute",
			}
			testutil.FailErr(t, "create parent", runstatetest.Start(t.Context(), mgr.Store, parent, projectDir, nil))
			child := &api.WorkflowRun{
				SessionID: "sess-1", WorkflowID: "plan", WorkflowVersion: "1.0.0",
				Status: api.WorkflowRunStatusRunning, CurrentPhase: "research", ParentRunID: &parent.ID,
			}
			testutil.FailErr(t, "create child", runstatetest.Start(t.Context(), mgr.Store, child, projectDir, nil))
			testutil.FailErr(t, "bind child_run.id on parent", runstatetest.SaveVars(t.Context(), mgr.Store, parent, projectDir, workflow.SetChildRunIDVar(nil, child.ID)))

			now := time.Now().UTC()
			child.Status = status
			child.CompletedAt = &now
			if status == api.WorkflowRunStatusFailed {
				child.Failure = &api.WorkflowFailure{
					Code: "TOPOLOGY_EXECUTION_FAILED", Message: "The workflow topology could not complete.", Retryable: false,
				}
			}
			testutil.FailErr(t, "commit terminal child", runstatetest.Save(t.Context(), mgr.Store, child))
			testutil.FailErr(t, "recover terminal child", mgr.Children.RecoverOpenRuns(t.Context()))

			resumed, err := mgr.Store.Runs.Get(t.Context(), parent.ID)
			testutil.FailErr(t, "load recovered parent", err)
			if resumed.Status != api.WorkflowRunStatusRunning {
				t.Fatalf("parent status = %q want running", resumed.Status)
			}
			vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), parent.ID)
			testutil.FailErr(t, "load recovered parent vars", err)
			childRun, _ := vars["child_run"].(map[string]any)
			if childRun["status"] != string(status) {
				t.Fatalf("child_run vars = %+v", childRun)
			}
		})
	}
}

func TestFailRejectsPausedAndPausedOnChildRuns(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		status api.WorkflowRunStatus
	}{
		{"paused", api.WorkflowRunStatusPaused},
		{"paused_on_child", api.WorkflowRunStatusPausedOnChild},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, _, _, projectDir := testManager(t)
			run := &api.WorkflowRun{
				SessionID: "sess-1", WorkflowID: "bugbash", WorkflowVersion: "1.1.1",
				Status: tc.status, CurrentPhase: "hunt", PauseReason: "user paused",
			}
			testutil.FailErr(t, "create run", runstatetest.Start(ctx, mgr.Store, run, projectDir, nil))
			_, err := mgr.Controls.Fail(ctx, run.ID, api.WorkflowFailure{
				Code: "TOPOLOGY_EXECUTION_FAILED", Message: "step failed", Phase: "hunt",
			})
			nr, ok := runstate.IsNotRunnable(err)
			if !ok || nr.Status != tc.status {
				t.Fatalf("Fail(%s) err = %v, want NotRunnableError(%s)", tc.status, err, tc.status)
			}
			got, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "reload run", err)
			if got.Status != tc.status || got.Failure != nil {
				t.Fatalf("run mutated by Fail: status=%q failure=%+v", got.Status, got.Failure)
			}
		})
	}
}

type failOnceManifestRuns struct {
	runstate.RunsRepository
	err error
}

func (f *failOnceManifestRuns) RunManifest(ctx context.Context, id string) (string, error) {
	if f.err != nil {
		err := f.err
		f.err = nil
		return "", err
	}
	return f.RunsRepository.RunManifest(ctx, id)
}

func TestFailReturnsReadErrorAndAllowsBrokenDefinitionKeepingChanges(t *testing.T) {
	ctx := t.Context()

	t.Run("transient manifest read error leaves run unchanged", func(t *testing.T) {
		mgr, _, _, _ := testManager(t)
		run, err := startRun(ctx, mgr, "sess-1", "bugbash", "1.1.1")
		testutil.FailErr(t, "start bugbash", err)
		readErr := errors.New("transient manifest read outage")
		mgr.Resolver.Runs = &failOnceManifestRuns{RunsRepository: mgr.Store.Runs, err: readErr}

		_, err = mgr.Controls.Fail(ctx, run.ID, api.WorkflowFailure{
			Code: "TOPOLOGY_EXECUTION_FAILED", Message: "step failed", Phase: "hunt",
		})
		if !errors.Is(err, readErr) {
			t.Fatalf("Fail err = %v, want %v", err, readErr)
		}
		got, err := mgr.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload run", err)
		if got.Status != api.WorkflowRunStatusRunning || got.Failure != nil {
			t.Fatalf("run changed after manifest read error: status=%q failure=%+v", got.Status, got.Failure)
		}
	})

	t.Run("broken stored definition fails run and keeps worker changes", func(t *testing.T) {
		mgr, _, _, projectDir := testManager(t)
		run := &api.WorkflowRun{
			SessionID: "sess-1", WorkflowID: "missing-flow", WorkflowVersion: "9.9.9",
			Status: api.WorkflowRunStatusRunning, CurrentPhase: "work",
		}
		testutil.FailErr(t, "create run with unavailable definition", runstatetest.Start(ctx, mgr.Store, run, projectDir, nil))
		failed, err := mgr.Controls.Fail(ctx, run.ID, api.WorkflowFailure{
			Code: "TOPOLOGY_EXECUTION_FAILED", Message: "step failed", Phase: "work",
		})
		testutil.FailErr(t, "Fail with broken definition", err)
		if failed.Status != api.WorkflowRunStatusFailed {
			t.Fatalf("status = %q, want failed", failed.Status)
		}
		teardowns, err := mgr.Store.Teardowns.PendingTeardowns(ctx)
		testutil.FailErr(t, "list teardowns", err)
		foundTeardown := false
		for _, td := range teardowns {
			if td.RunID != run.ID {
				continue
			}
			foundTeardown = true
			if td.AbortDelegation {
				t.Fatalf("broken definition teardown aborted delegation (losing worker changes): %+v", td)
			}
		}
		if !foundTeardown {
			t.Fatalf("expected pending teardown recorded to stop workers for run %s, got %+v", run.ID, teardowns)
		}
	})
}
