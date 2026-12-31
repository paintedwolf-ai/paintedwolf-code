package loopwake

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWaitDiagnosticsAndInjectedClockRecordPhasesWithoutTimerTicks(t *testing.T) {
	loop, store, _ := completionWaitFixture(t)
	reg := tools.NewDefaultRegistry()

	clock := programtest.NewManualClock()

	var published atomic.Bool
	var running atomic.Bool
	running.Store(false)
	deps := loopDepsSnapshotForTest(loop)
	deps.ProcessState = func(_, handle string) (bool, bool) {
		if handle == "missing" {
			return false, false
		}
		return true, running.Load()
	}
	deps.ProcessReport = func(_, _ string) (string, bool) {
		if !published.Load() {
			return "", false
		}
		return "handle=command-1 termination=exited exit_code=0", true
	}
	loop.SetDeps(deps)

	testutil.FailErr(t, "register wait with clock", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
		Store:       store,
		Clock:       clock,
		WorkerKnown: func(context.Context, string, string) (bool, error) { return true, nil },
	}))

	var mu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		mu.Lock()
		phases = append(phases, rec)
		mu.Unlock()
	})

	// Finished job with unpublished report does not return empty process_done; it parks.
	tctx := tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-unpublished",
	}}
	_, err := reg.Run(phaseCtx, "wait", completionWaitArgs(), tctx)
	testutil.FailErr(t, "wait on unpublished process", err)

	// Published report returns inline with status=process_done.
	published.Store(true)
	tctx.Identity.ToolCallID = "wait-ready"
	_, err = reg.Run(phaseCtx, "wait", completionWaitArgs(), tctx)
	testutil.FailErr(t, "wait on published process", err)

	mu.Lock()
	defer mu.Unlock()
	var sawUnpublished, sawSatisfied, sawParkedReturn, sawDoneReturn bool
	for _, p := range phases {
		if p.Phase == "exact_handle_outcome" && p.Outcome == "unpublished" {
			sawUnpublished = true
		}
		if p.Phase == "exact_handle_outcome" && p.Outcome == "satisfied" {
			sawSatisfied = true
		}
		if p.Phase == "wait_handler_return" && p.ToolCallID == "wait-unpublished" && p.Status == "parked" {
			sawParkedReturn = true
		}
		if p.Phase == "wait_handler_return" && p.ToolCallID == "wait-ready" && p.Status == "process_done" {
			sawDoneReturn = true
		}
	}
	if !sawUnpublished || !sawSatisfied || !sawParkedReturn || !sawDoneReturn {
		t.Fatalf("missing phase observations: unpub=%v sat=%v parked=%v done=%v phases=%+v",
			sawUnpublished, sawSatisfied, sawParkedReturn, sawDoneReturn, phases)
	}
}
