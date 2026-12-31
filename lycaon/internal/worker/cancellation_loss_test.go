package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const cancelLossReason = "root primary lost unstable writes: disk full"

type cancelLossMount struct {
	*adaptertest.Mounted
	released string
}

func (a *cancelLossMount) Release(ctx context.Context, id string) (adapter.ReleaseReceipt, error) {
	receipt, err := a.Mounted.Release(ctx, id)
	if err == nil && receipt.Settled {
		a.released = id
		receipt.Diagnostic = cancelLossReason
		receipt.LostWrites = []string{receipt.Diagnostic}
	}
	return receipt, err
}

func newCancelLossFixture(t *testing.T) (*layeredWorkerFixture, *adapter.Selector, *cancelLossMount) {
	t.Helper()
	selector := fixtureMountedSelector()
	mount := &cancelLossMount{Mounted: selector.LinuxAdapter.(*adaptertest.Mounted)}
	selector.LinuxAdapter = mount
	return newLayeredWorkerFixture(t, selector), selector, mount
}

func claimMountedCancelTask(t *testing.T, f *layeredWorkerFixture, parentSessionID, workflowRunID string) *api.WorkerTask {
	t.Helper()
	id, err := f.queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parentSessionID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkflowRunID:   workflowRunID,
		WorkspacePath:   f.source,
		WorkspaceRootID: "root-id",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		AgentType:       "implementer",
		Prompt:          "Update main.go",
		Brief:           "Update main.go",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "Enqueue", err)
	next, err := f.queue.ClaimNext(t.Context(), ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)
	claimed, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	claimed.ClaimToken = next.ClaimToken
	return claimed
}

func assertResultNamesWriteLoss(t *testing.T, task *api.WorkerTask, result *api.WorkerResult) {
	t.Helper()
	if result == nil {
		t.Fatalf("stored result is nil")
	}
	summary := result.Summary
	if !strings.Contains(summary, cancelLossReason) {
		t.Fatalf("stored result summary does not include write loss reason %q: %q", cancelLossReason, summary)
	}
	if !strings.Contains(summary, task.ID) && !strings.Contains(summary, task.AgentType) && (task.WorkerName == "" || !strings.Contains(summary, task.WorkerName)) {
		t.Fatalf("stored result summary does not identify worker (%s / %s): %q", task.ID, task.AgentType, summary)
	}
}

func assertSingleCanceledChatRecordWithLoss(t *testing.T, repos *store.Repositories, sessionID, jobID string) {
	t.Helper()
	msgs, err := repos.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "GetMessages", err)
	var completions []api.Message
	for _, msg := range msgs {
		if api.IsWorkerCompletionRecordMessage(msg) && msg.WorkerID == jobID {
			completions = append(completions, msg)
		}
	}
	if len(completions) != 1 {
		t.Fatalf("completion records for %s = %d want 1 (total messages=%d)", jobID, len(completions), len(msgs))
	}
	ws := completions[0].WorkerSummary
	if ws == nil || ws.Status != api.WorkerSummaryStatusCanceled {
		t.Fatalf("completion worker summary = %+v want canceled", ws)
	}
	if !strings.Contains(ws.Envelope, cancelLossReason) {
		t.Fatalf("completion envelope does not mention write loss reason %q: %q", cancelLossReason, ws.Envelope)
	}
}

func TestCancelReportsWriteLossAfterSettlingMountedWorker(t *testing.T) {
	f, selector, mount := newCancelLossFixture(t)
	task := f.claim(t)
	view := requireMountedView(t, selector, task.WorkspaceRoot)
	won, err := f.queue.RequestCancellation(t.Context(), task.ID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
	if err != nil || !won {
		t.Fatalf("request cancellation: won=%v err=%v", won, err)
	}
	result := &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	testutil.FailErr(t, "FinishCanceled", f.queue.FinishCanceled(t.Context(), task.ID, result))
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.WorkspaceRoot != "" || mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("canceled worker=%+v released=%q", got, mount.released)
	}
	if _, statErr := os.Stat(task.WorkspaceRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("cancellation kept an unchanged worker folder: %v", statErr)
	}
	assertResultNamesWriteLoss(t, task, got.Result)
	assertResultNamesWriteLoss(t, task, result)
	testutil.FailErr(t, "repeat settled cancellation", f.queue.FinishCanceled(t.Context(), task.ID, result))
}

func TestCancelServiceStoresWriteLossAndAppendsSingleChatRecord(t *testing.T) {
	ctx := t.Context()
	f, selector, mount := newCancelLossFixture(t)
	repos := store.NewSQL(f.db)
	mgr := session.NewHost(repos, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create parent", err)

	task := claimMountedCancelTask(t, f, parent.ID, "")
	view := requireMountedView(t, selector, task.WorkspaceRoot)

	svc := &CancelService{
		Queue:         f.queue,
		Tasks:         f.queue.reads,
		Events:        mgr.Coordinator.Workers,
		Cancellations: mgr.Workers.Cancellations,
		Reports: ChangeReportDeps{
			Messages: func(context.Context, string) ([]api.Message, error) { return nil, nil },
		},
	}
	out, err := svc.CancelForSession(ctx, parent.ID, task.ID, "wrong scope")
	testutil.FailErr(t, "CancelForSession", err)
	if out.Status != api.WorkerStatusCanceled {
		t.Fatalf("status = %q want canceled", out.Status)
	}
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("canceled worker=%+v released=%q", got, mount.released)
	}
	assertResultNamesWriteLoss(t, task, got.Result)
	assertSingleCanceledChatRecordWithLoss(t, repos, parent.ID, task.ID)
}

func TestRunStopServiceStoresWriteLossAndAppendsSingleChatRecord(t *testing.T) {
	ctx := t.Context()
	f, selector, mount := newCancelLossFixture(t)
	repos := store.NewSQL(f.db)
	mgr := session.NewHost(repos, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	runID := uuid.NewString()
	testdbseed.InsertWorkflowRun(t, f.db, runID, sess.ID, testdbseed.DefaultProjectID)
	f.queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})

	task := claimMountedCancelTask(t, f, sess.ID, runID)
	view := requireMountedView(t, selector, task.WorkspaceRoot)

	svc := &RunStopService{
		Queue:         f.queue,
		Tasks:         f.queue.reads,
		Holds:         mgr.Workers.Cards,
		Cancellations: mgr.Workers.Cancellations,
	}
	testutil.FailErr(t, "CancelWorkersByRunID", svc.CancelWorkersByRunID(ctx, runID, "workflow stopped"))
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled || mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("canceled worker=%+v released=%q", got, mount.released)
	}
	assertResultNamesWriteLoss(t, task, got.Result)
	assertSingleCanceledChatRecordWithLoss(t, repos, sess.ID, task.ID)
}

func TestFinishCanceledRetainsWriteLossAcrossFailedCancelJobCommit(t *testing.T) {
	ctx := t.Context()
	f, selector, mount := newCancelLossFixture(t)
	task := f.claim(t)
	view := requireMountedView(t, selector, task.WorkspaceRoot)
	won, err := f.queue.RequestCancellation(ctx, task.ID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
	if err != nil || !won {
		t.Fatalf("request cancellation: won=%v err=%v", won, err)
	}

	// Fail the first CancelJob commit after the mounted view has already been settled.
	triggerSQL := fmt.Sprintf(`CREATE TRIGGER fail_cancel_job_once
BEFORE UPDATE ON worker_jobs
WHEN NEW.id = '%s' AND NEW.status = 'canceled'
BEGIN
	SELECT RAISE(ABORT, 'injected cancel commit failure');
END;`, strings.ReplaceAll(task.ID, "'", "''"))
	_, err = f.db.ExecContext(ctx, triggerSQL)
	testutil.FailErr(t, "create trigger", err)

	first := &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	err = f.queue.FinishCanceled(ctx, task.ID, first)
	if err == nil {
		t.Fatal("first FinishCanceled unexpectedly succeeded despite injected commit failure")
	}
	if mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("mounted view was not settled before failed commit: released=%q active=%v", mount.released, mount.IsViewActive(view.ViewID))
	}
	stillPending, ok := f.queue.reads.Get(task.ID)
	if !ok || stillPending.Status == api.WorkerStatusCanceled {
		t.Fatalf("job should remain uncanceled after failed commit: %+v", stillPending)
	}

	_, err = f.db.ExecContext(ctx, `DROP TRIGGER fail_cancel_job_once`)
	testutil.FailErr(t, "drop trigger", err)

	second := &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}
	testutil.FailErr(t, "retry FinishCanceled", f.queue.FinishCanceled(ctx, task.ID, second))
	got, ok := f.queue.reads.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusCanceled {
		t.Fatalf("retried worker = %+v want canceled", got)
	}
	assertResultNamesWriteLoss(t, task, got.Result)
	assertResultNamesWriteLoss(t, task, second)
}

func TestReleaseFolderReturnsTrueOnWriteLoss(t *testing.T) {
	ctx := t.Context()
	f, selector, mount := newCancelLossFixture(t)
	task := f.claim(t)
	view := requireMountedView(t, selector, task.WorkspaceRoot)

	won, err := f.queue.store.CancelJob(ctx, task.ID, &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}, keptChanges{})
	if err != nil || !won {
		t.Fatalf("CancelJob: won=%v err=%v", won, err)
	}
	gone, err := branchDisposal{store: f.queue.store, workspaces: f.manager}.releaseBranch(ctx, task.ID, true)
	if !gone {
		t.Fatalf("releaseBranch gone=%v want true on write loss (err=%v)", gone, err)
	}
	var loss *adapter.ReleaseWriteLossError
	if !errors.As(err, &loss) {
		t.Fatalf("releaseBranch err = %v want ReleaseWriteLossError", err)
	}
	if mount.released != view.ViewID || mount.IsViewActive(view.ViewID) {
		t.Fatalf("mounted view not released: released=%q active=%v", mount.released, mount.IsViewActive(view.ViewID))
	}
	if _, statErr := os.Stat(task.WorkspaceRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("folder still exists after release with write loss: %v", statErr)
	}
}

type mixedLossDestroyManager struct {
	WorkerWorkspaceManager
	destroyErr error
}

func (m *mixedLossDestroyManager) DestroyWorkerWorkspace(context.Context, *workspace.Binding) error {
	return m.destroyErr
}

func TestIsOnlyWriteLossRejectsMixedErrorsAndReleaseFolderReturnsFalse(t *testing.T) {
	lossErr := &adapter.ReleaseWriteLossError{
		ViewID:    "view-mixed",
		AdapterID: adapter.AdapterFUSELinux,
		Details:   []string{cancelLossReason},
	}
	otherErr := &workspace.SettlementError{Err: errors.New("still mounted")}
	mixedErr := errors.Join(lossErr, otherErr)

	if !isOnlyWriteLoss(lossErr) {
		t.Fatal("isOnlyWriteLoss(lossErr) = false, want true")
	}
	if !isOnlyWriteLoss(fmt.Errorf("wrapped: %w", lossErr)) {
		t.Fatal("isOnlyWriteLoss(wrapped lossErr) = false, want true")
	}
	if isOnlyWriteLoss(mixedErr) {
		t.Fatal("isOnlyWriteLoss(joined loss + other error) = true, want false")
	}
	if isOnlyWriteLoss(errors.Join(fmt.Errorf("outer: %w", lossErr), otherErr)) {
		t.Fatal("isOnlyWriteLoss(wrapped loss + other error) = true, want false")
	}
	if isOnlyWriteLoss(nil) {
		t.Fatal("isOnlyWriteLoss(nil) = true, want false")
	}

	ctx := t.Context()
	f, _, _ := newCancelLossFixture(t)
	task := f.claim(t)
	won, err := f.queue.store.CancelJob(ctx, task.ID, &api.WorkerResult{Status: string(api.WorkerStatusCanceled)}, keptChanges{})
	if err != nil || !won {
		t.Fatalf("CancelJob: won=%v err=%v", won, err)
	}

	gone, err := branchDisposal{store: f.queue.store, workspaces: &mixedLossDestroyManager{
		WorkerWorkspaceManager: f.manager,
		destroyErr:             mixedErr,
	}}.releaseBranch(ctx, task.ID, true)
	if gone {
		t.Fatalf("releaseBranch gone = true on write loss joined with another error, want false (err=%v)", err)
	}
	var gotLoss *adapter.ReleaseWriteLossError
	var gotBlocked *workspace.SettlementError
	if !errors.As(err, &gotLoss) || !errors.As(err, &gotBlocked) {
		t.Fatalf("releaseBranch err = %v, want both ReleaseWriteLossError and SettlementError", err)
	}
}
