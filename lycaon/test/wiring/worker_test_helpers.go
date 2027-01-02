package wiring

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ObserveTurnWorkerRoster freezes the rounds visible at turn start.
func ObserveTurnWorkerRoster(t *testing.T, ctx context.Context, h *Harness, sessionID string) tools.TurnWorkerRoster {
	t.Helper()
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	aff, err := h.Boards.WorkerReader().SessionAffordances(ctx, actor)
	testutil.FailErr(t, "observe turn worker roster", err)
	return tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
}

// TaskToolArgs builds a bounded task charter and its write scope.
func TaskToolArgs(agentType, goal string, writePaths ...string) map[string]any {
	args := map[string]any{
		"agent_type": agentType,
		"brief": map[string]any{
			"goal": goal, "done_when": []any{"Return grounded results for the focused assignment."},
		},
	}
	if capable, ok := prompts.AgentMutationCapable(agentType); !ok || !capable {
		return args
	}
	paths := writePaths
	if len(paths) == 0 {
		paths = []string{"main.go"}
	}
	pathItems := make([]any, len(paths))
	for i, p := range paths {
		pathItems[i] = p
	}
	args["scope"] = map[string]any{
		"mode":  "write",
		"paths": pathItems,
	}
	return args
}

// MockCoordinatorCloseoutMarkdown builds a coordinator closeout citing each path.
func MockCoordinatorCloseoutMarkdown(synthesis string, citedPaths ...string) string {
	out := synthesis
	for _, path := range citedPaths {
		if path != "" {
			out += " [" + path + `:1 "x"]`
		}
	}
	return out
}

// MockWorkerCompletionJSON builds a worker finish-turn JSON report for wiring mocks.
// files_modified is host-authoritative (overlay diff), so a worker report never carries it.
func MockWorkerCompletionJSON(legStatus, brief string, objectives []string) string {
	remainingRisk := []string{}
	suggestedNextTask := ""
	if strings.TrimSpace(legStatus) != "complete" {
		remainingRisk = []string{"Worker reported incomplete work."}
		suggestedNextTask = "Dispatch a repair task."
	}
	payload := map[string]any{
		"leg_status":          legStatus,
		"objectives_met":      objectives,
		"remaining_risk":      remainingRisk,
		"suggested_next_task": suggestedNextTask,
		"brief":               brief,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// PromotePendingWriteOverlays lands completed write workers as the coordinator does, by their result handles.
func PromotePendingWriteOverlays(t testing.TB, ctx context.Context, h *Harness, projectID, parentSessionID string) error {
	if h == nil || h.Workers.Queue == nil || h.Sessions.Manager == nil || strings.TrimSpace(parentSessionID) == "" {
		return nil
	}
	jobs, err := h.Workers.Tasks.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if !job.EffectiveScope().IsWrite() {
			continue
		}
		if job.MergeStatus == api.WorkerMergeStatusMerged ||
			job.MergeStatus == api.WorkerMergeStatusRejected ||
			job.MergeStatus == api.WorkerMergeStatusOrphaned ||
			job.MergeStatus == api.WorkerMergeStatusAborted {
			continue
		}
		if strings.TrimSpace(job.WorkspaceRoot) == "" {
			continue
		}
		names, ok, err := h.Boards.WorkerRecords.NamesByJob(ctx, job.ID)
		if err != nil {
			return err
		}
		if !ok || names.Handle == "" {
			return fmt.Errorf("worker task %s has no result handle", job.ID)
		}
		call := WiringToolContext(parentSessionID, job.WorkspacePath)
		call.Identity.ToolCallID = "promote-" + job.ID
		if _, err := h.Decide(t, call, recordrelations.Landings, map[string]any{"overlay_id": names.Handle}); err != nil {
			return err
		}
	}
	h.Sessions.Manager.Coordinator.Batch.Reconcile(ctx, parentSessionID)
	return nil
}

// DrainPendingWorkerJobs runs all pending local worker jobs and waits until the queue is quiescent.
// parentSessionID, when non-empty, also drains deferred coordinator loop after workers finish.
func DrainPendingWorkerJobs(ctx context.Context, h *Harness, projectID, parentSessionID string) error {
	if h == nil || h.Workers.Queue == nil || h.Sessions.Manager == nil {
		return errors.New("harness worker queue or session manager missing")
	}
	exec := WiringWorkerExecutor(h)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.Workers.Outcomes.DeliverPending(ctx); err != nil {
			return err
		}
		task, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ClaimedBy:       "wiring-test",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		if errors.Is(err, worker.ErrNoPendingJobs) {
			if workerCycleQuiescent(ctx, h, projectID, parentSessionID) {
				if parentSessionID != "" {
					h.Sessions.Manager.Coordinator.Batch.Reconcile(ctx, parentSessionID)
					h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, parentSessionID)
				}
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		if task == nil {
			if workerCycleQuiescent(ctx, h, projectID, parentSessionID) {
				if parentSessionID != "" {
					h.Sessions.Manager.Coordinator.Batch.Reconcile(ctx, parentSessionID)
					h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, parentSessionID)
				}
				return nil
			}
			continue
		}
		result, err := executeWorkerWithinDrain(ctx, h, exec, *task)
		if err != nil {
			return err
		}
		settle := h.Workers.Queue.Complete
		if result.Status == string(api.WorkerStatusWaiting) {
			settle = func(ctx context.Context, task *api.WorkerTask, _ api.WorkerResult) (bool, error) {
				return h.Workers.Queue.Park(ctx, task)
			}
		}
		won, err := settle(ctx, task, result)
		if err != nil {
			return err
		}
		if !won {
			return worker.ErrClaimLost
		}
	}
}

type workerDrainResult struct {
	result api.WorkerResult
	err    error
}

func executeWorkerWithinDrain(
	ctx context.Context,
	h *Harness,
	exec *worker.LocalWorkerExecutor,
	task api.WorkerTask,
) (api.WorkerResult, error) {
	done := make(chan workerDrainResult, 1)
	go func() {
		result, err := exec.Execute(ctx, task, worker.RunContextForTask(task, task.WorkspacePath))
		done <- workerDrainResult{result: result, err: err}
	}()
	select {
	case out := <-done:
		return out.result, out.err
	case <-ctx.Done():
		// The harness deadline explicitly cancels checkpoint waits.
		lookupCtx, cancelLookup := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		current, ok := h.Workers.Tasks.Lookup(lookupCtx, task.ID)
		cancelLookup()
		if ok && current != nil && current.ChildSessionID != "" {
			h.Sessions.Manager.Runner.Execution.Cancel(current.ChildSessionID)
		}
		if out := <-done; out.err != nil {
			return out.result, out.err
		}
		return api.WorkerResult{}, ctx.Err()
	}
}

func workerQueueQuiescent(ctx context.Context, h *Harness, projectID string) bool {
	running, err := h.Workers.Tasks.List(ctx, projectID, api.WorkerStatusRunning)
	if err != nil || len(running) > 0 {
		return false
	}
	pending, err := h.Workers.Tasks.List(ctx, projectID, api.WorkerStatusPending)
	if err != nil {
		return false
	}
	for _, job := range pending {
		if api.PrerequisitesReady(&job) || len(job.AfterWorkers) != len(job.Dependencies) {
			return false
		}
	}
	return true
}

func workerCycleQuiescent(
	ctx context.Context,
	h *Harness,
	projectID, parentSessionID string,
) bool {
	if !workerQueueQuiescent(ctx, h, projectID) {
		return false
	}
	if parentSessionID == "" {
		return true
	}
	occupied, err := workeroutcomes.ParentSessionRuntimeOccupied(
		ctx, h.Workers.Tasks, projectID, parentSessionID,
	)
	return err == nil && !occupied
}

// FailOnEndedWorker fails t when a worker job in the project ended without completing, so a
// wait for an outcome that needs the job stops on the job's own failure.
func FailOnEndedWorker(t testing.TB, h *Harness, ctx context.Context, projectID string) {
	t.Helper()
	ended, err := h.Workers.Tasks.List(ctx, projectID, api.WorkerStatusFailed, api.WorkerStatusCanceled)
	testutil.FailErr(t, "list ended worker jobs", err)
	for _, task := range ended {
		t.Fatalf("worker job %s (%s) ended %s: %s", task.ID, task.AgentType, task.Status, task.Error)
	}
}

// WaitForIntegrate waits until the worker batch of sess has changes to
// integrate. It fails as soon as the batch went past that step, or settled
// with nothing to integrate.
func WaitForIntegrate(ctx context.Context, t testing.TB, h *Harness, sess *api.Session) {
	t.Helper()
	phases := batch.AllPhases()
	testutil.WaitFor(t, "the batch reaches integrate", func() bool {
		FailOnEndedWorker(t, h, ctx, sess.ProjectID)
		reading := h.Sessions.Manager.Workers.State.ForSessionWithReading(ctx, sess)
		state := reading.State
		testutil.FailErr(t, "read the worker batch", errors.Join(state.WorkersUnread, state.WorkflowUnread))
		if state.BatchPhase == batch.PhaseIntegrate {
			return true
		}
		past := slices.Index(phases, state.BatchPhase) > slices.Index(phases, batch.PhaseIntegrate)
		settled := len(reading.Parent.SettledWorkers()) > 0 && reading.Parent.WholeSetWait("").Satisfied
		if past || settled && len(state.PendingOverlayIDs) == 0 {
			t.Fatalf("the batch is in %s with nothing to integrate\n%s", state.BatchPhase, describeWorkers(ctx, h, sess.ProjectID))
		}
		return false
	})
}

// waitForRunEnd waits until the workflow run ended and fails when it ended in
// another way than want.
func waitForRunEnd(ctx context.Context, t testing.TB, h *Harness, runID string, want api.WorkflowRunStatus) *api.WorkflowRun {
	t.Helper()
	var run *api.WorkflowRun
	testutil.WaitFor(t, "the workflow run ends", func() bool {
		var err error
		run, err = h.Workflows.Manager.Store.Runs.Get(ctx, runID)
		testutil.FailErr(t, "read the workflow run", err)
		return run.Status.IsTerminal()
	})
	if run.Status != want {
		t.Fatalf("workflow run ended %s in phase %s, want %s\n%s", run.Status, run.CurrentPhase, want, describeWorkers(ctx, h, run.ProjectID))
	}
	return run
}

// describeWorkers tells how each worker job of the project ended.
func describeWorkers(ctx context.Context, h *Harness, projectID string) string {
	tasks, err := h.Workers.Tasks.List(ctx, projectID)
	if err != nil {
		return err.Error()
	}
	var out strings.Builder
	for _, task := range tasks {
		result, err := json.Marshal(task.Result)
		fmt.Fprintf(&out, "job %s (%s): %s, merge %q, overlay %q, result %s %v\nlast tool result: %s\n",
			task.ID, task.AgentType, task.Status, task.MergeStatus, task.OverlayID, result, err, lastToolResult(ctx, h, task.ChildSessionID))
	}
	return out.String()
}

// FailOnFruitlessWorker also fails t when a job completed with a failed result and no change
// to land. It is for waits that need what the worker produced, not only the end of its round.
func FailOnFruitlessWorker(t testing.TB, h *Harness, ctx context.Context, projectID string) {
	t.Helper()
	FailOnEndedWorker(t, h, ctx, projectID)
	completed, err := h.Workers.Tasks.List(ctx, projectID, api.WorkerStatusComplete)
	testutil.FailErr(t, "list completed worker jobs", err)
	for _, task := range completed {
		succeeded := task.Result != nil && api.WorkerSummaryStatus(task.Result.Status).IsSucceeded()
		if !succeeded && !api.WorkerTaskOverlayOpen(&task) {
			result, _ := json.Marshal(task.Result)
			t.Fatalf("worker job %s (%s) completed with a failed result and no change to land: %s", task.ID, task.AgentType, result)
		}
	}
}
