package loopwake

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowReleasePreservesPendingOwners(t *testing.T) {
	h := newWholeSetHarness(t, "session")
	wf := &toggleHoldWF{run: &api.WorkflowRun{ID: "run", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"}, approvalWait: true}
	deps := loopDepsForTest()
	deps.WorkflowSource = workflowFixturePorts(wf)
	deps.GetSession = func(ctx context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, ctx.Err()
	}
	var mu sync.Mutex
	seen := map[anchor.ID]int{}
	deps.RunPrompt = func(ctx context.Context, input HostWakeActionableInput) (*promptresult.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			t.Errorf("released wake cancelled with caller: %v", ctx.Err())
		}
		seen[input.Wake]++
		return &promptresult.Result{}, nil
	}
	owed := trackOwed(&deps)
	h.loop.SetDeps(deps)
	ctx, id := t.Context(), h.sessionID
	l := h.loop.Nudges
	h.loop.Waits.OnTurnComplete(ctx, id, HostTurnFacts())
	owed.finish(t, h.loop, id, finishedWorker("job"))
	l.deferNudge(ctx, id, newSettlementWake("run"))
	q := l.sessionPendingQueue(id)
	if !q.hasHeld() || !q.hasDeferred() || !h.loop.Waits.IsSleeping(id) {
		t.Fatal("missing held or deferred work before approval")
	}

	finish := h.loop.Admission.BeginPromptExecution(ctx, id)
	wf.setHolds(false, false, false)
	request, cancel := context.WithCancel(ctx)
	cancel()
	l.ResumeWorkflow(request, id, anchor.FeedbackReceived)
	if h.loop.Waits.IsSleeping(id) || !l.HasPendingLoopWakes(id) || h.loop.Turns.Busy() {
		t.Fatal("workflow release did not yield to the active prompt")
	}
	finish()
	h.loop.Turns.WaitForAsyncTurns(ctx)
	mu.Lock()
	defer mu.Unlock()
	if seen[anchor.PhaseAdvanced] != 1 || seen[anchor.LoopWake] != 1 || seen[anchor.WorkerTaskFinished] > 1 || l.HasPendingLoopWakes(id) {
		t.Fatalf("delivered = %v, pending = %t", seen, l.HasPendingLoopWakes(id))
	}
	// The first of these turns shows the finished job, whichever wake started it.
	left, err := deps.OwedResults(ctx, id)
	testutil.FailErr(t, "read owed results", err)
	if len(left) != 0 {
		t.Fatalf("still owed after the released turns: %v", left)
	}
}

func TestWorkflowReleaseHonorsStopAndRetirement(t *testing.T) {
	h := newWholeSetHarness(t, "session")
	l, id := h.loop.Nudges, h.sessionID
	h.loop.Waits.setExplicitlyStopped(id, true)
	l.deferNudge(t.Context(), id, newSettlementWake("run"))
	l.ResumeWorkflow(t.Context(), id, "")
	if !l.sessionPendingQueue(id).hasDeferred() || h.loop.Turns.Busy() {
		t.Fatal("stopped session consumed deferred work")
	}
	l.ClearPending(id, api.WakeReasonUserStopped)
	finish, owned := l.lifetimes.retire(id)
	if !owned {
		t.Fatal("expected session retirement")
	}
	defer finish()
	l.ResumeWorkflow(t.Context(), id, "")
	if _, exists := l.pendingQueues.Load(id); exists || l.HasPendingLoopWakes(id) || h.promptCount.Load() != 0 {
		t.Fatal("workflow release reopened a retired session")
	}
}
