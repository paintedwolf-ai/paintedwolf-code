package loopwake

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNamedWorkerWaitEndsOnRunningWorkerWakesLiveAndAfterRestart(t *testing.T) {
	ctx := t.Context()
	workerNames := map[string]string{
		"job-fixer":    "fixer",
		"job-reviewer": "reviewer",
	}

	type wakeCase struct {
		name        string
		wantOutcome awaitstore.Outcome
		nudge       func(loop *LoopEngine, sessionID, jobID string)
	}
	cases := []wakeCase{
		{
			name:        "message",
			wantOutcome: awaitstore.OutcomeMessage,
			nudge: func(loop *LoopEngine, sessionID, jobID string) {
				loop.Nudges.NudgeWorkerMessage(ctx, sessionID, jobID)
			},
		},
		{
			name:        "notice",
			wantOutcome: awaitstore.OutcomeNotice,
			nudge: func(loop *LoopEngine, sessionID, jobID string) {
				loop.Nudges.NudgeWorkerRoundNotice(ctx, sessionID, jobID, anchor.Envelope{})
			},
		},
		{
			name:        "prerequisite_blocked",
			wantOutcome: awaitstore.OutcomeNotice,
			nudge: func(loop *LoopEngine, sessionID, jobID string) {
				loop.Nudges.NudgeWorkerPrerequisiteBlocked(ctx, sessionID, jobID, anchor.Envelope{})
			},
		},
	}

	configure := func(loop *LoopEngine, store *awaitstore.Store) {
		deps := loopDepsForTest()
		deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
			return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkerName = func(_ context.Context, jobID string) (string, error) {
			return workerNames[jobID], nil
		}
		deps.ParentWorkerReading = func(_ context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{
				Known: true, CoordinatorSessionID: sess.ID,
				Workers: []workeroutcomes.WorkerReading{
					{Key: workeroutcomes.WorkerRoundKey{WorkerName: "fixer", JobID: "job-fixer"}, JobStatus: api.WorkerStatusRunning},
					{Key: workeroutcomes.WorkerRoundKey{WorkerName: "reviewer", JobID: "job-reviewer"}, JobStatus: api.WorkerStatusRunning},
				},
			}, nil
		}
		loop.SetDeps(deps)
		loop.Subscriptions.SetWaitStore(store)
	}

	for _, tc := range cases {
		for _, afterRestart := range []bool{false, true} {
			mode := "live"
			if afterRestart {
				mode = "after_restart"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				loop, store := completionWaitFixture(t)
				configure(loop, store)
				takeUpWait(t, loop, store, "s1", waitOn(WaitTriggerNextWorkerDone, "fixer"))

				targetLoop := loop
				if afterRestart {
					targetLoop = NewLoopEngine()
					configure(targetLoop, store)
					testutil.FailErr(t, "recover wait leases", RecoverWaitLeases(ctx, targetLoop.Subscriptions, store))
				}

				// Control: a different worker must not end the wait.
				tc.nudge(targetLoop, "s1", "job-reviewer")
				if !targetLoop.Waits.IsSleeping("s1") {
					t.Fatalf("unrelated worker wake broke wait on fixer")
				}
				if _, active, err := store.ForSession(ctx, "s1"); err != nil || !active {
					t.Fatalf("unrelated worker wake settled lease: active=%v err=%v", active, err)
				}

				// Target: the named worker's wake carries jobID in legID and must end the wait.
				tc.nudge(targetLoop, "s1", "job-fixer")
				if targetLoop.Waits.IsSleeping("s1") {
					t.Fatalf("named worker %s wake did not break sleep", tc.name)
				}
				if _, active, err := store.ForSession(ctx, "s1"); err != nil || active {
					t.Fatalf("named worker %s wake did not settle lease: active=%v err=%v", tc.name, active, err)
				}
				winner, ready := targetLoop.Deliveries.waitWinner("s1")
				if !ready {
					t.Fatalf("expected settled wait winner for %s", tc.name)
				}
				if winner.Condition.Kind != string(WaitTriggerNextWorkerDone) || winner.Condition.Outcome != tc.wantOutcome {
					t.Fatalf("winner = %+v, want kind=%s outcome=%s", winner.Condition, WaitTriggerNextWorkerDone, tc.wantOutcome)
				}
				if len(winner.Condition.Handles) != 1 || winner.Condition.Handles[0] != "fixer" {
					t.Fatalf("winner handles = %v, want [fixer]", winner.Condition.Handles)
				}
			})
		}
	}
}

func TestMixedUnscopedAndScopedConditionsMatchIndependently(t *testing.T) {
	ctx := t.Context()

	t.Run("process_done live stored and recovered", func(t *testing.T) {
		for _, afterRestart := range []bool{false, true} {
			mode := "live"
			if afterRestart {
				mode = "after_restart"
			}
			t.Run(mode, func(t *testing.T) {
				loop, store := completionWaitFixture(t)
				configure := func(target *LoopEngine) {
					deps := processCycleLoopDeps(true)
					deps.ProcessState = func(_, handle string) (bool, bool) {
						return handle == "proc-a" || handle == "proc-b", true
					}
					target.SetDeps(deps)
					target.Subscriptions.SetWaitStore(store)
				}
				configure(loop)

				takeUpWait(t, loop, store, "s1", waitOn(WaitTriggerProcessDone), waitOn(WaitTriggerProcessDone, "proc-a"))

				targetLoop := loop
				if afterRestart {
					targetLoop = NewLoopEngine()
					configure(targetLoop)
					testutil.FailErr(t, "recover leases", RecoverWaitLeases(ctx, targetLoop.Subscriptions, store))
				}

				if !targetLoop.Waits.SessionSleepingOnProcess("s1", "proc-b") {
					t.Fatal("unscoped process_done condition must match proc-b")
				}
				var pendingEvents int
				deps := loopDepsSnapshotForTest(targetLoop)
				deps.PublishWaitLease = func(_ context.Context, _ string, lease WaitLease) {
					if lease.Delivery == api.WaitDeliveryStateReportPending {
						pendingEvents++
					}
				}
				targetLoop.SetDeps(deps)
				targetLoop.Waits.WaitReportPending(ctx, "s1", "proc-b")
				targetLoop.Waits.WaitReportPending(ctx, "s1", "proc-b")
				if pendingEvents != 1 {
					t.Fatalf("report_pending publications = %d, want 1", pendingEvents)
				}
				_ = targetLoop.Nudges.Nudge(ctx, "s1", anchor.ProcessFinished, "", "proc-b", anchor.Envelope{})
				if targetLoop.Waits.IsSleeping("s1") {
					t.Fatal("proc-b completion must end wait containing unscoped process_done")
				}
				if _, active, err := store.ForSession(ctx, "s1"); err != nil || active {
					t.Fatalf("stored wait lease stayed active after proc-b completion: active=%v err=%v", active, err)
				}
				if winner := settledWinner(t, store, "s1"); winner.Kind != string(WaitTriggerProcessDone) || !slices.Equal(winner.Handles, []string{"proc-b"}) {
					t.Fatalf("settled process winner = %+v, want process_done handle [proc-b]", winner)
				}
			})
		}
	})

	t.Run("next_worker_done live stored and recovered", func(t *testing.T) {
		workerNames := map[string]string{"job-a": "worker-a", "job-b": "worker-b"}
		for _, afterRestart := range []bool{false, true} {
			mode := "live"
			if afterRestart {
				mode = "after_restart"
			}
			t.Run(mode, func(t *testing.T) {
				loop, store := completionWaitFixture(t)
				configure := func(target *LoopEngine) {
					deps := loopDepsForTest()
					deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
						return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
					}
					deps.WorkerName = func(_ context.Context, jobID string) (string, error) { return workerNames[jobID], nil }
					deps.ParentWorkerReading = func(_ context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
						return workeroutcomes.ParentReading{
							Known: true, CoordinatorSessionID: sess.ID,
							Workers: []workeroutcomes.WorkerReading{
								{Key: workeroutcomes.WorkerRoundKey{WorkerName: "worker-a", JobID: "job-a"}, JobStatus: api.WorkerStatusRunning},
								{Key: workeroutcomes.WorkerRoundKey{WorkerName: "worker-b", JobID: "job-b"}, JobStatus: api.WorkerStatusRunning},
							},
						}, nil
					}
					target.SetDeps(deps)
					target.Subscriptions.SetWaitStore(store)
				}
				configure(loop)

				takeUpWait(t, loop, store, "s1", waitOn(WaitTriggerNextWorkerDone), waitOn(WaitTriggerNextWorkerDone, "worker-a"))

				targetLoop := loop
				if afterRestart {
					targetLoop = NewLoopEngine()
					configure(targetLoop)
					testutil.FailErr(t, "recover leases", RecoverWaitLeases(ctx, targetLoop.Subscriptions, store))
				}

				targetLoop.Nudges.NudgeWorkerMessage(ctx, "s1", "job-b")
				if targetLoop.Waits.IsSleeping("s1") {
					t.Fatal("worker-b wake must end wait containing unscoped next_worker_done")
				}
				if _, active, err := store.ForSession(ctx, "s1"); err != nil || active {
					t.Fatalf("stored worker wait lease stayed active after worker-b wake: active=%v err=%v", active, err)
				}
				if winner := settledWinner(t, store, "s1"); winner.Kind != string(WaitTriggerNextWorkerDone) || winner.Outcome != awaitstore.OutcomeMessage || !slices.Equal(winner.Handles, []string{"worker-b"}) {
					t.Fatalf("settled worker winner = %+v, want next_worker_done message handle [worker-b]", winner)
				}
			})
		}
	})
}

// settledWinner reads the condition that ended the session's only wait.
func settledWinner(t *testing.T, store *awaitstore.Store, sessionID string) awaitstore.Condition {
	t.Helper()
	var encoded string
	testutil.FailErr(t, "read settled winner", store.DB.QueryRowContext(t.Context(),
		`SELECT winner_json FROM wait_leases WHERE session_id = ? AND status = 'resolved'`, sessionID).Scan(&encoded))
	var winner awaitstore.Condition
	testutil.FailErr(t, "decode settled winner", json.Unmarshal([]byte(encoded), &winner))
	return winner
}
