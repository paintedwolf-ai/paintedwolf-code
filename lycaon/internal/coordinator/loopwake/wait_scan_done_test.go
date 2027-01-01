package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDefaultSubscriptionsExcludeScanDone(t *testing.T) {
	if hasWaitTriggerInSlice(DefaultCoordinatorWaitTriggers(true), WaitTriggerScanDone) {
		t.Fatal("default wait set must not include scan_done")
	}
}

func TestWaitEventMatchesScanDoneRequiresSubscription(t *testing.T) {
	subscribed := []WaitTrigger{WaitTriggerTimer, WaitTriggerScanDone}
	if !waitEventMatches(subscribed, waitMatchInput{Wake: anchor.ScanFinished}) {
		t.Fatal("scan_done nudge must wake a scan_done subscription")
	}
	if waitEventMatches([]WaitTrigger{WaitTriggerTimer}, waitMatchInput{Wake: anchor.ScanFinished}) {
		t.Fatal("scan_done nudge must not wake without subscription")
	}
	if waitEventMatches(nil, waitMatchInput{Wake: anchor.ScanFinished}) {
		t.Fatal("scan_done nudge must not wake the default wait set")
	}
}

func TestOwedScanBreaksSubscribedSleepOnly(t *testing.T) {
	loop := NewLoopEngine()
	deps := loopDepsForTest()
	deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
		return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
	}
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	deadline := time.Now().UTC().Add(10 * time.Minute)
	loop.Waits.EnterSleep(context.Background(), "scan-waiter", deadline, "waiting for scan", []WaitTrigger{WaitTriggerTimer, WaitTriggerScanDone}, nil, SleepMoverHost, SleepHoldExplicitWait)
	loop.Waits.EnterSleep(context.Background(), "worker-waiter", deadline, "waiting for workers", DefaultCoordinatorWaitTriggers(false), nil, SleepMoverHost, SleepHoldExplicitWait)

	owed.finish(t, loop, "scan-waiter", finishedScan("scan-1"))
	owed.finish(t, loop, "worker-waiter", finishedScan("scan-1"))

	if loop.Waits.IsSleeping("scan-waiter") {
		t.Fatal("scan_done nudge must break a subscribed sleep")
	}
	if !loop.Waits.IsSleeping("worker-waiter") {
		t.Fatal("scan_done nudge must not break an unsubscribed sleep")
	}
}
