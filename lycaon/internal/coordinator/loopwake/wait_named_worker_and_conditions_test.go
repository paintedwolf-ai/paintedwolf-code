package loopwake

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/await/awaittest"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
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
		deps.WorkerName = func(_ context.Context, jobID string) string {
			return workerNames[jobID]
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
				loop, store, _ := completionWaitFixture(t)
				configure(loop, store)
				reg := tools.NewDefaultRegistry()
				testutil.FailErr(t, "register wait", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
					Store:       store,
					WorkerKnown: func(_ context.Context, _, handle string) bool { return handle == "fixer" || handle == "reviewer" },
				}))

				tctx := tools.ToolContext{Identity: tools.InvocationIdentity{
					SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, Agent: "coordinator", ToolCallID: "wait-named",
				}}
				args := map[string]any{
					"reason":     "wait for fixer",
					"timeout_ms": 60000,
					"conditions": []any{map[string]any{"kind": "next_worker_done", "handles": []any{"fixer"}}},
				}
				raw, err := reg.Run(ctx, "wait", args, tctx)
				testutil.FailErr(t, "park named worker wait", err)
				var res WaitToolResult
				testutil.FailErr(t, "decode wait result", json.Unmarshal([]byte(raw), &res))
				if res.Status != "parked" || res.LeaseID == "" {
					t.Fatalf("expected parked lease, got %+v", res)
				}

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
				loop, store, _ := completionWaitFixture(t)
				configure := func(target *LoopEngine) {
					deps := processCycleLoopDeps(true)
					deps.ProcessState = func(_, handle string) (bool, bool) {
						return handle == "proc-a" || handle == "proc-b", true
					}
					target.SetDeps(deps)
					target.Subscriptions.SetWaitStore(store)
				}
				configure(loop)

				reg := tools.NewDefaultRegistry()
				testutil.FailErr(t, "register wait", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
					Store:       store,
					WorkerKnown: func(context.Context, string, string) bool { return true },
				}))
				tctx := tools.ToolContext{Identity: tools.InvocationIdentity{
					SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, Agent: "coordinator", ToolCallID: "wait-proc",
				}}
				args := map[string]any{
					"reason":     "wait for any process or proc-a",
					"timeout_ms": 60000,
					"conditions": []any{
						map[string]any{"kind": "process_done"},
						map[string]any{"kind": "process_done", "handles": []any{"proc-a"}},
					},
				}
				raw, err := reg.Run(ctx, "wait", args, tctx)
				testutil.FailErr(t, "park mixed process wait", err)
				var res WaitToolResult
				testutil.FailErr(t, "decode wait result", json.Unmarshal([]byte(raw), &res))
				if res.Status != "parked" {
					t.Fatalf("status = %q, want parked", res.Status)
				}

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
				loop, store, _ := completionWaitFixture(t)
				configure := func(target *LoopEngine) {
					deps := loopDepsForTest()
					deps.GetSession = func(_ context.Context, sessionID string) (*api.Session, error) {
						return &api.Session{ID: sessionID, Status: api.SessionStatusIdle}, nil
					}
					deps.WorkerName = func(_ context.Context, jobID string) string { return workerNames[jobID] }
					target.SetDeps(deps)
					target.Subscriptions.SetWaitStore(store)
				}
				configure(loop)

				reg := tools.NewDefaultRegistry()
				testutil.FailErr(t, "register wait", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
					Store:       store,
					WorkerKnown: func(_ context.Context, _, handle string) bool { return handle == "worker-a" || handle == "worker-b" },
				}))
				tctx := tools.ToolContext{Identity: tools.InvocationIdentity{
					SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, Agent: "coordinator", ToolCallID: "wait-worker",
				}}
				args := map[string]any{
					"reason":     "wait for any worker or worker-a",
					"timeout_ms": 60000,
					"conditions": []any{
						map[string]any{"kind": "next_worker_done"},
						map[string]any{"kind": "next_worker_done", "handles": []any{"worker-a"}},
					},
				}
				raw, err := reg.Run(ctx, "wait", args, tctx)
				testutil.FailErr(t, "park mixed worker wait", err)
				var res WaitToolResult
				testutil.FailErr(t, "decode wait result", json.Unmarshal([]byte(raw), &res))
				if res.Status != "parked" {
					t.Fatalf("status = %q, want parked", res.Status)
				}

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

func TestImmediateAndParkedWatchWaitLogOutcomeAndLease(t *testing.T) {
	ctx := t.Context()
	clock := newWW03ManualClock(time.Now().UTC())
	loop, leases, reg := ww03WaitFixture(t, clock, nil, nil)
	scanOpen := false
	deps := processCycleLoopDeps(true)
	deps.ProcessState = func(_ string, handle string) (bool, bool) { return handle == "command-1", true }
	deps.ScanCycleOpen = func(context.Context, string) bool { return scanOpen }
	loop.SetDeps(deps)

	watches := watch.NewStore(leases.DB, clock, watch.ProjectRootAuthority(leases.DB))
	loop.Subscriptions.SetWatchStore(watches)
	owner := watch.Owner{Kind: watch.OwnerSession, SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}
	handoff, err := watches.HandoffDerivedCommand(ctx, owner, watch.Authority{RootSessionID: owner.SessionID}, "command-1", 0)
	testutil.FailErr(t, "handoff running command", err)

	var mu sync.Mutex
	var phases []awaitstore.PhaseRecord
	phaseCtx := awaittest.CapturePhases(t, func(rec awaitstore.PhaseRecord) {
		mu.Lock()
		phases = append(phases, rec)
		mu.Unlock()
	})

	args := map[string]any{
		"reason":     "wait on watch or scan",
		"timeout_ms": 60000,
		"conditions": []any{
			map[string]any{"kind": "watch_match", "handles": []any{handoff.WatchHandle}},
			map[string]any{"kind": "scan_done"},
		},
	}

	// Immediate watch wait settlement must log its outcome status.
	tctxImmediate := tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "s1", ProjectID: owner.ProjectID, Agent: "coordinator", ToolCallID: "watch-immediate",
	}}
	raw, err := reg.Run(phaseCtx, "wait", args, tctxImmediate)
	testutil.FailErr(t, "immediate watch wait", err)
	var immRes WaitToolResult
	testutil.FailErr(t, "decode immediate watch wait", json.Unmarshal([]byte(raw), &immRes))
	if immRes.Status != string(WaitTriggerScanDone) {
		t.Fatalf("immediate status = %q, want %s", immRes.Status, WaitTriggerScanDone)
	}

	// Parked watch wait must log parked status and lease ID.
	scanOpen = true
	tctxParked := tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "s1", ProjectID: owner.ProjectID, Agent: "coordinator", ToolCallID: "watch-parked",
	}}
	raw, err = reg.Run(phaseCtx, "wait", args, tctxParked)
	testutil.FailErr(t, "parked watch wait", err)
	var parkRes WaitToolResult
	testutil.FailErr(t, "decode parked watch wait", json.Unmarshal([]byte(raw), &parkRes))
	if parkRes.Status != "parked" || parkRes.LeaseID == "" {
		t.Fatalf("parked result = %+v", parkRes)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawImmediate, sawParked bool
	for _, p := range phases {
		if p.Phase != "wait_handler_return" {
			continue
		}
		if p.ToolCallID == "watch-immediate" && p.Status == string(WaitTriggerScanDone) && !p.Failed {
			sawImmediate = true
		}
		if p.ToolCallID == "watch-parked" && p.Status == "parked" && p.LeaseID == parkRes.LeaseID && !p.Failed {
			sawParked = true
		}
	}
	if !sawImmediate || !sawParked {
		t.Fatalf("missing watch wait phase records: immediate=%v parked=%v phases=%+v", sawImmediate, sawParked, phases)
	}
}

func TestDeliverEndedWaitTextsDequeuesOnlyAfterSuccess(t *testing.T) {
	ctx := t.Context()
	loop := NewLoopEngine()
	loop.Deliveries.rememberEndedWait("sess", awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: "p1", Outcome: awaitstore.OutcomeInterrupted, Report: "first"})
	loop.Deliveries.rememberEndedWait("sess", awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: "p2", Outcome: awaitstore.OutcomeInterrupted, Report: "second"})
	loop.Deliveries.rememberEndedWait("sess", awaitstore.Condition{Kind: string(WaitTriggerProgramDone), ProgramID: "p3", Outcome: awaitstore.OutcomeInterrupted, Report: "third"})

	appendErr := errors.New("transcript append failed")
	var delivered []string
	attempts := 0
	err := loop.Deliveries.DeliverEndedWaitTexts(ctx, "sess", func(_ context.Context, text string) error {
		attempts++
		if attempts == 2 {
			return appendErr
		}
		delivered = append(delivered, text)
		return nil
	})
	if !errors.Is(err, appendErr) {
		t.Fatalf("first DeliverEndedWaitTexts error = %v, want %v", err, appendErr)
	}
	if len(delivered) != 1 || !strings.Contains(delivered[0], "first") {
		t.Fatalf("delivered before failure = %v, want only first wait", delivered)
	}

	err = loop.Deliveries.DeliverEndedWaitTexts(ctx, "sess", func(_ context.Context, text string) error {
		delivered = append(delivered, text)
		return nil
	})
	testutil.FailErr(t, "retry DeliverEndedWaitTexts", err)
	if len(delivered) != 3 || !strings.Contains(delivered[1], "second") || !strings.Contains(delivered[2], "third") {
		t.Fatalf("delivered after retry = %v, want [first, second, third]", delivered)
	}

	extra := 0
	err = loop.Deliveries.DeliverEndedWaitTexts(ctx, "sess", func(_ context.Context, _ string) error {
		extra++
		return nil
	})
	testutil.FailErr(t, "third DeliverEndedWaitTexts", err)
	if extra != 0 {
		t.Fatalf("extra deliveries after queue drained = %d, want 0", extra)
	}
}
