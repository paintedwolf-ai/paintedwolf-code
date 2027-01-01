package loopwake_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func (f *namedWait) nudge(kind, job string) {
	ctx := f.t.Context()
	switch kind {
	case "round":
		f.loop.Nudges.NudgeWorkerRoundNotice(ctx, "parent", job, anchor.Envelope{})
	case "blocked":
		f.loop.Nudges.NudgeWorkerPrerequisiteBlocked(ctx, "parent", job, anchor.Envelope{})
	case "message":
		f.loop.Nudges.NudgeWorkerMessage(ctx, "parent", job)
	default:
		f.t.Fatalf("unknown nudge %q", kind)
	}
}

func TestNamedWaitRejectsEarlierNotices(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	for _, kind := range []string{"round", "blocked", "message"} {
		t.Run(kind, func(t *testing.T) {
			f := newNamedWait(t)
			id := f.add("reader")
			old := f.job(id, "child-reader", "earlier", "parent")
			f.arm()
			f.nameUnavailable.Store(true)
			f.nudge(kind, old)
			f.checkActive()
			if !f.db.Fired() {
				t.Fatal("notice did not encounter the unreadable name")
			}
			lease, _, err := f.leases.ForSession(t.Context(), "parent")
			testutil.FailErr(t, "read old lease", err)
			won, err := f.leases.SettleLease(t.Context(), lease.ID, "interrupted", awaitstore.Condition{})
			testutil.FailErr(t, "interrupt old lease", err)
			if !won {
				t.Fatal("old wait was already settled")
			}
			f.settle(old)
			f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", old)
			current := f.job(id, "child-reader", "current", "parent")
			f.arm()
			f.nameUnavailable.Store(false)
			f.loop.Subscriptions.AskAgain(t.Context())
			f.checkActive()
			f.nudge(kind, current)
			if kind == "message" {
				f.checkOutcome(awaitstore.OutcomeMessage)
			} else {
				f.checkOutcome(awaitstore.OutcomeNotice)
			}
		})
	}
}

func TestNamedWaitRejectsNoticeAfterSettlement(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	f := newNamedWait(t)
	job := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
	f.arm()
	f.settle(job)
	f.nudge("message", job)
	f.checkActive()
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", job)
	f.checkOutcome(awaitstore.OutcomeSatisfied)
}

func TestNamedWaitRechecksNoticeAtCommit(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	profile, err := sandbox.ParseToolProfile([]byte(`id: supervisor
tools:
  task: sticky
  wait: sticky
wait_conditions: [next_worker_done]
`), nil)
	testutil.FailErr(t, "parse supervisor profile", err)
	for _, tc := range []struct {
		name    string
		profile *sandbox.ToolProfile
	}{{"coordinator", nil}, {"worker", &profile}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNamedWaitProfile(t, tc.profile)
			id := f.add("reader")
			old := f.job(id, "child-reader", "earlier", "parent")
			_, err := f.call("wait", "reader")
			testutil.FailErr(t, "wait for reader", err)
			lease, active, err := f.leases.ForSession(t.Context(), "parent")
			testutil.FailErr(t, "read lease", err)
			if !active || lease.WorkerJobID != f.caller.WorkerJobID {
				t.Fatalf("wrong wait owner: %+v", lease)
			}
			// As after a restart, the durable lease stands on its own.
			f.loop.Waits.BreakSleep(t.Context(), "parent", "restart", false)
			f.afterReading = func() {
				f.settle(old)
				f.job(id, "child-reader", "current", "parent")
			}
			f.nudge("blocked", old)
			f.checkActive()
			f.nudge("blocked", "current")
			f.checkOutcome(awaitstore.OutcomeNotice)
			f.loop.Turns.WaitForAsyncTurns(t.Context())
		})
	}
}

func TestNamedWaitReceivesRunningWorkerNotices(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	for _, kind := range []string{"round", "blocked", "message"} {
		t.Run(kind, func(t *testing.T) {
			f := newNamedWait(t)
			id := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
			peer := f.job(f.add("peer"), "child-peer", "job-peer", "parent")
			if kind != "blocked" {
				_, err := f.db.ExecContext(t.Context(), "UPDATE worker_jobs SET status='running'")
				testutil.FailErr(t, "run workers", err)
			}
			_, err := f.call("wait", "reader")
			testutil.FailErr(t, "wait for reader", err)
			f.checkActive()
			f.nudge(kind, peer)
			f.checkActive()
			f.nameUnavailable.Store(true)
			f.nudge(kind, id)
			if !f.db.Fired() {
				t.Fatal("notice bypassed the worker name lookup")
			}
			f.checkActive()
			f.nameUnavailable.Store(false)
			f.loop.Subscriptions.AskAgain(t.Context())
			want := awaitstore.OutcomeNotice
			if kind == "message" {
				want = awaitstore.OutcomeMessage
			}
			f.checkOutcome(want)
		})
	}
}

// The durable lease can be visible before the coordinator enters sleep.
func TestNamedWaitReceivesBlockedPrerequisiteBeforeSleep(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	f := newNamedWait(t)
	job := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
	f.arm()
	f.loop.Nudges.NudgeWorkerPrerequisiteBlocked(t.Context(), "parent", job, anchor.Envelope{})
	f.checkOutcome(awaitstore.OutcomeNotice)
}
