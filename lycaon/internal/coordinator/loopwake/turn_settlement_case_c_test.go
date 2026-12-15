package loopwake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeProgramClock struct {
	*testutil.FakeClock
}

func (c fakeProgramClock) AfterFunc(d time.Duration, f func()) func() bool {
	t := time.AfterFunc(d, f)
	return t.Stop
}

type toggleHoldWF struct {
	mu             sync.Mutex
	run            *api.WorkflowRun
	pendingAsk     bool
	approvalWait   bool
	hostObligation bool
	holdKinds      []string
}

func (w *toggleHoldWF) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.run, nil
}

func (w *toggleHoldWF) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pendingAsk {
		return map[string]any{"user_decision": map[string]any{"work": map[string]any{"pending": true}}}, nil
	}
	if w.approvalWait {
		return map[string]any{"human_approval": map[string]any{"active": true, "ready": true}}, nil
	}
	return map[string]any{}, nil
}

func (w *toggleHoldWF) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.approvalWait, nil
}

func (w *toggleHoldWF) HostObligationHeld(context.Context, string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hostObligation, nil
}

func (w *toggleHoldWF) HostObligationHoldKinds(context.Context, string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.holdKinds...)
}

func (w *toggleHoldWF) setHolds(ask, approval, host bool) {
	w.mu.Lock()
	w.pendingAsk = ask
	w.approvalWait = approval
	w.hostObligation = host
	w.mu.Unlock()
}

// Case C1a: Three-hour awaiting-user branch is unreachable with any outstanding
// work, open progress, unknown read, or non-settled disposition.
func TestCaseC_IneligibleHostTurnsNeverArmUserSleep(t *testing.T) {
	boolFalse := false
	ineligibleCases := []struct {
		name    string
		facts   TurnSettlementFacts
		reading workeroutcomes.ParentReading
		readErr error
		recheck bool
	}{
		{
			name:  "active running worker",
			facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-run"},
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:   workeroutcomes.WorkerRoundKey{WorkerID: "w1", WorkerName: "auditor", JobID: "job-1"},
					State: workerstate.Working,
				}},
			},
		},
		{
			name:  "parked worker round",
			facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-park"},
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:    workeroutcomes.WorkerRoundKey{WorkerID: "w7", WorkerName: "reader", JobID: "job-7"},
					State:  workerstate.Working,
					Reason: workerstate.ReasonParked,
					Parked: true,
				}},
			},
		},
		{
			name:    "pending outcome delivery",
			facts:   TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-deliv"},
			reading: workeroutcomes.ParentReading{Known: true, PendingDeliveryJobs: []string{"job-7"}},
		},
		{
			name: "unaccounted worker outcome", recheck: true,
			facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-unacc"},
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w7", WorkerName: "reader", JobID: "job-7"},
					State:             workerstate.Delivered,
					Unaccounted:       true,
					UnaccountedJobs:   []string{"job-7"},
					LatestResultJobID: "job-7",
				}},
			},
		},
		{
			name: "unresolved overlay", recheck: true,
			facts:   TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-ovl"},
			reading: workeroutcomes.ParentReading{Known: true, PendingOverlayJobs: []string{"job-write"}},
		},
		{
			name: "asking worker decision", recheck: true,
			facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-ask"},
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:             workeroutcomes.WorkerRoundKey{WorkerID: "w2", WorkerName: "impl", JobID: "job-2"},
					State:           workerstate.Asking,
					DecisionPending: true,
				}},
			},
		},
		{
			name: "actionable failed prerequisite", recheck: true,
			facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-prereq"},
			reading: workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:          workeroutcomes.WorkerRoundKey{WorkerID: "w3", WorkerName: "dep", JobID: "job-3"},
					State:        workerstate.Waiting,
					Prerequisite: workeroutcomes.PrerequisiteState{Held: true, ActionableFailure: true},
				}},
			},
		},
		{name: "open required progress", recheck: true, facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-prog", OpenRequiredProgress: true}, reading: workeroutcomes.ParentReading{Known: true}},
		{name: "unknown progress read", recheck: true, facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-prog-err", ProgressReadUnknown: true}, reading: workeroutcomes.ParentReading{Known: true}},
		{name: "unknown worker read", recheck: true, facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-worker-err"}, readErr: errors.New("sqlite busy")},
		{name: "live dependency", facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-dep", HasLiveDependency: true}, reading: workeroutcomes.ParentReading{Known: true}},
		{name: "explicit ordinary settled false", facts: TurnSettlementFacts{Origin: TurnOriginHost, TurnID: "t-not-settled", OrdinarySettled: &boolFalse}, reading: workeroutcomes.ParentReading{Known: true}},
	}
	for _, tc := range ineligibleCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-ineligible")
			h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
			h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
			h.loop.Nudges.maxReadRetryAttempts = 2
			h.setReading(tc.reading, tc.readErr)
			cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, tc.facts)
			want := UserTurnContinues
			if tc.recheck {
				want = UserTurnSettleOnQuiescence
			}
			if cont != want {
				t.Fatalf("continuation = %v, want %v", cont, want)
			}
			if h.loop.Waits.IsSleeping(h.sessionID) {
				rec, _ := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				t.Fatalf("three-hour SleepMoverUser branch must be unreachable; got sleep %+v", rec)
			}
			h.loop.Nudges.ClearPending(h.sessionID, api.WakeReasonTurnSettled)
		})
	}
}

// Case C1b: Side reply with open progress schedules assignment continuation;
// a normal settled host turn records host-derived metadata with no fabricated
// tool ID and stays quiet past the full 3-hour CoordinatorMaxSleep limit.
func TestCaseC_SideReplyAndSettledHostTurnClockExpiry(t *testing.T) {

	t.Run("side reply with open progress settles reply and schedules assignment continuation", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-side-reply")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
		cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
			Origin:               TurnOriginHost,
			TurnID:               "t-side",
			RunID:                "run-1",
			SideReply:            true,
			OpenRequiredProgress: true,
		})
		if cont != UserTurnSettled {
			t.Fatalf("side reply continuation = %v, want UserTurnSettled", cont)
		}
		if h.loop.Waits.IsSleeping(h.sessionID) {
			t.Fatal("side reply must not arm awaiting-user sleep")
		}
		testutil.WaitFor(t, "side reply schedules continuation for open assignment progress", func() bool {
			return h.promptCount.Load() == 1
		})
	})

	t.Run("normal settled host turn records metadata and stays quiet past 3h", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-settled-3h")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{Known: true, Generation: gen}, nil)

		cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
			Origin: TurnOriginHost,
			TurnID: "turn-settled-1",
		})
		if cont != UserTurnSettled {
			t.Fatalf("continuation = %v, want UserTurnSettled", cont)
		}
		rec, ok := h.loop.Waits.ActiveSleepRecord(h.sessionID)
		if !ok {
			t.Fatal("expected active idle-after-host sleep record")
		}
		if rec.Kind != SleepHoldIdleAfterHost || rec.Origin != TurnOriginHost ||
			rec.HoldOwner != SleepMoverUser || rec.Trigger != "turn_settlement" {
			t.Fatalf("unexpected sleep record: %+v", rec)
		}
		if rec.TurnID != "turn-settled-1" || rec.Tool != "" || rec.ToolCallID != "" || rec.LeaseID != "" {
			t.Fatalf("must record TurnID and no fabricated tool/lease ID: %+v", rec)
		}
		if rec.DecisionReason != idleAfterHostReason {
			t.Fatalf("DecisionReason = %q, want %q", rec.DecisionReason, idleAfterHostReason)
		}
		wantLimit := settings.DefaultSessionLimits().CoordinatorMaxSleep()
		gotDuration := rec.Until.Sub(h.clock.Now().UTC())
		if gotDuration != wantLimit {
			t.Fatalf("idle sleep duration = %v, want full CoordinatorMaxSleep %v", gotDuration, wantLimit)
		}

		// Expire the controllable clock past 3 hours: normal settled session stays quiet.
		h.clock.Advance(wantLimit + time.Hour)
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		if h.promptCount.Load() != 0 {
			t.Fatalf("prompts = %d after 3h clock expiry, want 0", h.promptCount.Load())
		}
	})
}

// Case C2: Generation-guarded idle installation aborts or cancels obsolete idle
// projection when a late worker result commits before or across registration,
// and drains the owed event to an ordinary coordinator turn.
func TestCaseC_IdleBoundaryRecheckCancelsObsoleteIdleOnLateWorkerResult(t *testing.T) {
	for _, phase := range []string{"before_tx_verify", "after_register"} {
		t.Run(phase, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-race-"+phase)
			h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

			var fired atomic.Bool
			h.loop.Waits.idleArmHook = func(p string) {
				if p != phase || !fired.CompareAndSwap(false, true) {
					return
				}
				// Late worker result commits to SQLite, advancing parent_generation.
				gen := h.bumpGen()
				h.setReading(workeroutcomes.ParentReading{
					Known:      true,
					Generation: gen,
					Workers: []workeroutcomes.WorkerReading{{
						Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w7", WorkerName: "reader", JobID: "job-7"},
						State:             workerstate.Delivered,
						Unaccounted:       true,
						UnaccountedJobs:   []string{"job-7"},
						LatestResultJobID: "job-7",
					}},
				}, nil)
				h.loop.Nudges.deferNudge(t.Context(), h.sessionID, pendingLoopWake{
					wake:            anchor.WorkerTaskFinished,
					inform:          anchor.WorkerTaskFinished,
					completingJobID: "job-7",
				})
			}

			cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
				Origin: TurnOriginHost,
				TurnID: "turn-race",
			})
			if cont != UserTurnContinues {
				t.Fatalf("continuation = %v, want UserTurnContinues on generation race", cont)
			}
			if h.loop.Waits.IsSleeping(h.sessionID) {
				rec, _ := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				t.Fatalf("obsolete idle projection was not canceled: %+v", rec)
			}
			testutil.WaitFor(t, "drained late worker result runs one prompt", func() bool {
				return h.promptCount.Load() == 1
			})
		})
	}
}

// Case C3a: Stale idle-after-host (typed and legacy) yields immediately.
func TestCaseC_StaleIdleAfterHostYieldsImmediately(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "typed"
		if legacy {
			name = "legacy_injected"
		}
		t.Run(name, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-stale-"+name)
			h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
			if legacy {
				h.loop.Waits.EnterSleep(t.Context(), h.sessionID, h.clock.Now().Add(3*time.Hour),
					idleAfterHostReason, AwaitUserWaitTriggers(false), nil, SleepMoverUser)
			} else {
				cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, HostTurnFacts())
				if cont != UserTurnSettled {
					t.Fatalf("setup continuation = %v, want UserTurnSettled", cont)
				}
			}
			if !h.loop.Waits.IsSleeping(h.sessionID) {
				t.Fatal("expected idle-after-host sleep armed before replay")
			}

			h.loop.Nudges.NudgeAfterWorkerJobTerminal(
				t.Context(), h.sessionID, "job-7",
				anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
			)
			testutil.WaitFor(t, "stale idle yields to owed worker result", func() bool {
				return h.promptCount.Load() == 1
			})
			if h.loop.Waits.IsSleeping(h.sessionID) {
				t.Fatal("stale idle-after-host sleep must be broken on yield")
			}
		})
	}
}

// Case C3b: Pending ask_user, human approval, and host obligation stay quiet
// until released and then drain still-owed work once via DrainPending.
func TestCaseC_GenuineHoldsDrainOnceOnRelease(t *testing.T) {
	genuineHoldCases := []struct {
		name     string
		ask      bool
		approval bool
		hostOb   bool
		wantKind SleepHoldKind
	}{
		{name: "pending ask_user", ask: true, wantKind: SleepHoldPendingAsk},
		{name: "human approval", approval: true, wantKind: SleepHoldHumanApproval},
		{name: "host obligation", hostOb: true, wantKind: SleepHoldHostObligation},
	}
	for _, tc := range genuineHoldCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-hold-"+tc.name)
			wf := &toggleHoldWF{
				run:            &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
				pendingAsk:     tc.ask,
				approvalWait:   tc.approval,
				hostObligation: tc.hostOb,
				holdKinds:      []string{"scan"},
			}
			deps := loopDepsForTest()
			deps.WorkflowSource = workflowFixturePorts(wf)
			deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
				return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
			}
			deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{Known: true}, nil
			}
			deps.CompletionOwed = func(context.Context, string, string) (bool, error) { return true, nil }
			deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
				h.promptCount.Add(1)
				return &promptresult.Result{}, nil
			}
			h.loop.SetDeps(deps)

			if cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, HostTurnFacts()); cont != UserTurnContinues {
				t.Fatalf("continuation = %v, want UserTurnContinues for genuine hold", cont)
			}
			rec, ok := h.loop.Waits.ActiveSleepRecord(h.sessionID)
			if !ok || rec.Kind != tc.wantKind {
				t.Fatalf("hold record = (%v, %+v), want kind %s", ok, rec, tc.wantKind)
			}

			for range 2 {
				h.loop.Nudges.NudgeAfterWorkerJobTerminal(
					t.Context(), h.sessionID, "job-held-1",
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
				)
			}
			h.loop.Turns.WaitForAsyncTurns(t.Context())
			if h.promptCount.Load() != 0 {
				t.Fatalf("prompts = %d while genuinely held, want 0", h.promptCount.Load())
			}
			if !h.loop.Waits.IsSleeping(h.sessionID) {
				t.Fatal("genuine hold must remain armed while worker finish is held")
			}

			wf.setHolds(false, false, false)
			h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
			testutil.WaitFor(t, "released hold drains owed worker result once", func() bool {
				return h.promptCount.Load() == 1
			})
			h.loop.Turns.WaitForAsyncTurns(t.Context())
			if h.promptCount.Load() != 1 {
				t.Fatalf("prompts = %d after hold release, want exactly 1", h.promptCount.Load())
			}
		})
	}
}

// Case C3c: Explicit stop never reopens; active sibling keeps all_workers_idle quiet.
func TestCaseC_ExplicitStopAndActiveSiblingPreserveIsolation(t *testing.T) {

	t.Run("explicit stop never reopens on late worker finish", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-explicit-stop")
		h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
		h.loop.Waits.StopSleep(t.Context(), h.sessionID)

		ticket := h.loop.Nudges.NudgeAfterWorkerJobTerminal(
			t.Context(), h.sessionID, "job-late",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
		)
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		if h.promptCount.Load() != 0 {
			t.Fatalf("prompts = %d after explicit stop, want 0", h.promptCount.Load())
		}
		if ticket == nil {
			t.Fatal("expected wake ticket")
		}
	})

	t.Run("active sibling work keeps all_workers_idle quiet until sibling finishes", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-active-sibling")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		h.setReading(workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{{
				Key:   workeroutcomes.WorkerRoundKey{WorkerID: "w2", WorkerName: "sibling", JobID: "job-2"},
				State: workerstate.Working,
			}},
		}, nil)
		h.loop.Waits.EnterSleep(t.Context(), h.sessionID, time.Now().UTC().Add(10*time.Minute),
			"waiting on workers", []WaitTrigger{WaitTriggerTimer, WaitTriggerAllWorkersIdle}, nil, SleepMoverHost)

		h.loop.Nudges.NudgeAfterWorkerJobTerminal(
			t.Context(), h.sessionID, "job-1",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
		)
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		if h.promptCount.Load() != 0 {
			t.Fatalf("prompts = %d while sibling active, want 0", h.promptCount.Load())
		}

		// Sibling finishes -> deferred wake drains once.
		h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
		h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-2")
		testutil.WaitFor(t, "deferred wake drains when sibling finishes", func() bool {
			return h.promptCount.Load() == 1
		})
	})
}

// Case C4: When an unrelated process/program wait owns the durable lease,
// turn settlement and unrelated worker finishes preserve its deadline and delivery.
func TestCaseC_UnrelatedProcessWaitPreservesDeadlineAndDelivery(t *testing.T) {
	h := newWholeSetHarness(t, "sess-proc-lease")
	h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
	h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
	deadline := time.Now().UTC().Add(15 * time.Minute)
	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID:  h.sessionID,
		ProjectID:  h.projectID,
		ToolCallID: "call-proc-1",
		ProfileID:  "coordinator",
		Deadline:   deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerProcessDone), Handles: []string{"build-cmd"}}},
		Reason:     "waiting for build command",
	})
	testutil.FailErr(t, "arm process lease", err)
	h.loop.Waits.enterSleep(t.Context(), h.sessionID, sleepArm{
		until:          deadline,
		reason:         lease.Reason,
		triggers:       []WaitTrigger{WaitTriggerTimer, WaitTriggerProcessDone},
		processHandles: []string{"build-cmd"},
		mover:          SleepMoverHost,
		caller:         waitCaller{tool: "wait", toolCallID: "call-proc-1"},
		holdKind:       SleepHoldExplicitWait,
		trigger:        "wait_tool",
		leaseID:        lease.ID,
	})

	// OnTurnComplete must preserve the active process lease (not replace with idle sleep).
	cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, HostTurnFacts())
	if cont != UserTurnContinues {
		t.Fatalf("continuation = %v, want UserTurnContinues to preserve active lease", cont)
	}
	rec, ok := h.loop.Waits.ActiveSleepRecord(h.sessionID)
	if !ok || rec.LeaseID != lease.ID || !rec.Until.Equal(deadline) {
		t.Fatalf("process lease overwritten: %+v (want lease %q deadline %v)", rec, lease.ID, deadline)
	}

	// Unrelated worker finish must NOT break the process lease or alter its deadline.
	h.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), h.sessionID, "job-unrelated",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	rec, ok = h.loop.Waits.ActiveSleepRecord(h.sessionID)
	if !ok || rec.LeaseID != lease.ID || !rec.Until.Equal(deadline) {
		t.Fatalf("unrelated worker finish altered process lease: %+v", rec)
	}

	// Process exit resolves and delivers the original lease.
	h.loop.Nudges.NudgeProcessFinished(t.Context(), h.sessionID, "build-cmd", anchor.Envelope{})
	select {
	case delivery := <-h.resumeCh:
		if delivery.LeaseID != lease.ID || delivery.Condition.Kind != string(WaitTriggerProcessDone) {
			t.Fatalf("unexpected delivery: %+v", delivery)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for process lease delivery")
	}
}

// Case C5: Deduplication keys by (owner, run, job, outcome, lease) and never
// collapses distinct jobs for the same worker name; accounted completions and
// stale batch generations cannot reopen a turn.
func TestCaseC_DeduplicationByJobAndAccountedStaleCannotReopen(t *testing.T) {
	t.Run("duplicate deliveries for same job collapse while distinct jobs for same worker both run", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-dedup")
		h.setReading(workeroutcomes.ParentReading{Known: true}, nil)
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{Known: true}, nil
		}
		deps.WorkerName = func(context.Context, string) string { return "auditor" }
		var deliveredJobs []string
		var mu sync.Mutex
		deps.RunPrompt = func(_ context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			deliveredJobs = append(deliveredJobs, in.CompletingJobID)
			mu.Unlock()
			h.promptCount.Add(1)
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)

		finishExec := h.loop.Admission.BeginPromptExecution(t.Context(), h.sessionID)
		// Duplicate delivery of job-1 (same owner, run, job, outcome, lease).
		h.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), h.sessionID, "job-1", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		h.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), h.sessionID, "job-1", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		// Distinct second round job-2 for the SAME worker name "auditor".
		h.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), h.sessionID, "job-2", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		finishExec()

		testutil.WaitFor(t, "both distinct jobs run once each", func() bool {
			return h.promptCount.Load() == 2
		})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		mu.Lock()
		defer mu.Unlock()
		if len(deliveredJobs) != 2 || deliveredJobs[0] != "job-1" || deliveredJobs[1] != "job-2" {
			t.Fatalf("delivered jobs = %v, want [job-1 job-2]", deliveredJobs)
		}
	})

	t.Run("already accounted completion cannot reopen a turn", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-accounted")
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
		}
		deps.CompletionOwed = func(context.Context, string, string) (bool, error) { return false, nil }
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			h.promptCount.Add(1)
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)

		h.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), h.sessionID, "job-done", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		if h.promptCount.Load() != 0 {
			t.Fatalf("accounted completion reopened turn: prompts = %d", h.promptCount.Load())
		}
	})
}

// Case C6a: Fresh-process restart recovers pre-migration unaccounted results
// with zero sessions.worker_generation and no armed wait lease.
func TestCaseC_RestartRecoveryFromPreMigrationUnaccountedResult(t *testing.T) {
	h := newWholeSetHarness(t, "sess-restart-owed")
	_, err := h.db.ExecContext(t.Context(), `
		INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
		VALUES('job-7', ?, ?, 'repo-researcher', 'complete', 'p', 'b', '2026-12-12T20:48:00Z')`,
		h.projectID, h.sessionID)
	testutil.FailErr(t, "seed worker_jobs", err)
	_, err = h.db.ExecContext(t.Context(), `
		INSERT INTO worker_results(id, worker_job_id, status, result_json, created_at)
		VALUES('res-7', 'job-7', 'complete', '{}', '2026-12-12T20:48:01Z')`)
	testutil.FailErr(t, "seed worker_results", err)

	fresh := NewLoopEngine()
	fresh.Subscriptions.SetWaitStore(h.awaitDB)
	var freshPrompts atomic.Int32
	deps := loopDepsForTest()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{
			Known: true,
			Workers: []workeroutcomes.WorkerReading{{
				Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w7", WorkerName: "reader", JobID: "job-7"},
				State:             workerstate.Delivered,
				Unaccounted:       true,
				UnaccountedJobs:   []string{"job-7"},
				LatestResultJobID: "job-7",
			}},
		}, nil
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		freshPrompts.Add(1)
		return &promptresult.Result{}, nil
	}
	fresh.SetDeps(deps)

	testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), fresh.Subscriptions, h.awaitDB))
	testutil.WaitFor(t, "fresh loop recovers pre-migration unaccounted outcome without armed lease", func() bool {
		return freshPrompts.Load() == 1
	})
}

// Case C6b: Fresh-process boot recovery retries transient read failure and
// refuses to reawaken durably stopped or superseded assignments.
func TestCaseC_RestartRecoveryRetriesTransientReadAndRespectsStop(t *testing.T) {
	t.Run("transient read failure retries and wakes on recovery", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-restart-retry")
		_, err := h.db.ExecContext(t.Context(), `
			INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
			VALUES('job-r1', ?, ?, 'repo-researcher', 'complete', 'p', 'b', '2026-12-12T20:48:00Z')`,
			h.projectID, h.sessionID)
		testutil.FailErr(t, "seed worker_jobs", err)
		_, err = h.db.ExecContext(t.Context(), `
			INSERT INTO worker_results(id, worker_job_id, status, result_json, created_at)
			VALUES('res-r1', 'job-r1', 'complete', '{}', '2026-12-12T20:48:01Z')`)
		testutil.FailErr(t, "seed worker_results", err)

		fresh := NewLoopEngine()
		fresh.Subscriptions.SetWaitStore(h.awaitDB)
		fresh.Nudges.retryBaseDelay = 5 * time.Millisecond
		fresh.Nudges.maxReadRetryAttempts = 4
		var reads atomic.Int32
		var freshPrompts atomic.Int32
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			if reads.Add(1) <= 2 {
				return workeroutcomes.ParentReading{}, errors.New("transient sqlite busy during boot")
			}
			return workeroutcomes.ParentReading{
				Known: true,
				Workers: []workeroutcomes.WorkerReading{{
					Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w1", WorkerName: "reader", JobID: "job-r1"},
					State:             workerstate.Delivered,
					Unaccounted:       true,
					UnaccountedJobs:   []string{"job-r1"},
					LatestResultJobID: "job-r1",
				}},
			}, nil
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			freshPrompts.Add(1)
			return &promptresult.Result{}, nil
		}
		fresh.SetDeps(deps)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), fresh.Subscriptions, h.awaitDB))
		testutil.WaitFor(t, "boot recovery retries transient read failure and wakes once", func() bool {
			return freshPrompts.Load() == 1
		})
	})

	for _, mode := range []string{"durably_stopped", "superseded_closed_batch"} {
		t.Run(mode, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-restart-"+mode)
			_, err := h.db.ExecContext(t.Context(), `
				INSERT INTO worker_jobs(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
				VALUES('job-s1', ?, ?, 'repo-researcher', 'complete', 'p', 'b', '2026-12-12T20:48:00Z')`,
				h.projectID, h.sessionID)
			testutil.FailErr(t, "seed worker_jobs", err)
			_, err = h.db.ExecContext(t.Context(), `
				INSERT INTO worker_results(id, worker_job_id, status, result_json, created_at)
				VALUES('res-s1', 'job-s1', 'complete', '{}', '2026-12-12T20:48:01Z')`)
			testutil.FailErr(t, "seed worker_results", err)

			fresh := NewLoopEngine()
			fresh.Subscriptions.SetWaitStore(h.awaitDB)
			var freshPrompts atomic.Int32
			deps := loopDepsForTest()
			wf := StubLoopWF{run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"}}
			if mode == "superseded_closed_batch" {
				wf.vars = map[string]any{"coordinator_batch": map[string]any{"phase": string(batch.PhaseClosed), "seq": 2}}
			}
			deps.WorkflowSource = workflowFixturePorts(wf)
			if mode == "durably_stopped" {
				deps.HostTurnBlocked = func(context.Context, string) bool { return true }
			}
			deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
				return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
			}
			deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{
					Known: true,
					Workers: []workeroutcomes.WorkerReading{{
						Key:               workeroutcomes.WorkerRoundKey{WorkerID: "w1", WorkerName: "reader", JobID: "job-s1"},
						State:             workerstate.Delivered,
						Unaccounted:       true,
						UnaccountedJobs:   []string{"job-s1"},
						LatestResultJobID: "job-s1",
					}},
				}, nil
			}
			deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
				freshPrompts.Add(1)
				return &promptresult.Result{}, nil
			}
			fresh.SetDeps(deps)

			testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), fresh.Subscriptions, h.awaitDB))
			fresh.Turns.WaitForAsyncTurns(t.Context())
			if freshPrompts.Load() != 0 {
				t.Fatalf("mode=%s: fresh recovery reopened stopped/superseded assignment (%d prompts)", mode, freshPrompts.Load())
			}
		})
	}
}

// Case C6c: Unknown state uses bounded recovery and surfaces host failure on exhaustion.
func TestCaseC_UnknownStateUsesBoundedRecoveryAndSurfacesFailure(t *testing.T) {
	h := newWholeSetHarness(t, "sess-unknown-exhaust")
	var readCalls atomic.Int32
	var exhaustedCount atomic.Int32
	var exhaustedErr atomic.Value
	exhaustedDone := make(chan struct{})
	var exhaustedOnce sync.Once
	deps := loopDepsForTest()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
	}
	deps.CompletionOwed = func(context.Context, string, string) (bool, error) {
		readCalls.Add(1)
		return true, errors.New("worker store temporarily unavailable")
	}
	deps.OnReadRecoveryExhausted = func(_ context.Context, _ string, err error) {
		if err != nil {
			exhaustedErr.Store(err.Error())
		}
		exhaustedCount.Add(1)
		exhaustedOnce.Do(func() { close(exhaustedDone) })
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		h.promptCount.Add(1)
		return &promptresult.Result{}, nil
	}
	h.loop.SetDeps(deps)
	h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
	h.loop.Nudges.maxReadRetryAttempts = 3

	h.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), h.sessionID, "job-unknown",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
	)
	testutil.AwaitClosed(t, "bounded read recovery exhausts and surfaces failure", exhaustedDone)
	testutil.WaitFor(t, "read retry ownership drains after exhaustion", func() bool {
		return !h.loop.Nudges.sessionPendingQueue(h.sessionID).retry.hasPending()
	})
	if h.loop.Nudges.readRetryArmed(h.sessionID) {
		t.Fatal("read retry must not remain armed after exhaustion")
	}
	q := h.loop.Nudges.sessionPendingQueue(h.sessionID)
	q.retry.mu.Lock()
	timerScheduled := q.retry.timer != nil
	inFlight := q.retry.inFlight
	pendingLen := len(q.retry.pending)
	episode := q.retry.episode
	exhaustedEpisode := q.retry.exhaustedEpisode
	q.retry.mu.Unlock()
	if timerScheduled || inFlight != 0 || pendingLen != 0 || episode == 0 || exhaustedEpisode != episode {
		t.Fatalf("retry state not cleanly drained after exhaustion: timer=%v inFlight=%d pending=%d episode=%d exhausted=%d",
			timerScheduled, inFlight, pendingLen, episode, exhaustedEpisode)
	}
	if got := readCalls.Load(); got != 4 {
		t.Fatalf("CompletionOwed calls = %d, want 4 (1 initial + 3 retries)", got)
	}
	if exhaustedCount.Load() != 1 {
		t.Fatalf("exhausted callbacks = %d, want 1 (no blind polling)", exhaustedCount.Load())
	}
	if h.promptCount.Load() != 0 {
		t.Fatalf("prompts = %d during unknown state, want 0 (no model call to diagnose state)", h.promptCount.Load())
	}
	if h.loop.Waits.IsSleeping(h.sessionID) {
		t.Fatal("unknown state must not fabricate idle sleep")
	}
	if got, _ := exhaustedErr.Load().(string); got == "" {
		t.Fatal("expected non-empty error surfaced on exhaustion")
	}
}

// Case C7: Concurrent race interleaving of OnTurnComplete, worker finishes,
// duplicate deliveries, and DrainPending under -race.
func TestCaseC_ConcurrentSettlementAndLateWorkerDeliveryRace(t *testing.T) {
	h := newWholeSetHarness(t, "sess-race-stress")
	h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range 20 {
			_ = h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
				Origin: TurnOriginHost,
				TurnID: "turn-concurrent",
			})
			if i%5 == 0 {
				h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			gen := h.bumpGen()
			h.setReading(workeroutcomes.ParentReading{Known: true, Generation: gen}, nil)
			h.loop.Nudges.NudgeAfterWorkerJobTerminal(
				t.Context(), h.sessionID, "job-race",
				anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
			)
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			h.loop.Nudges.NudgeAfterWorkerJobTerminal(
				t.Context(), h.sessionID, "job-race",
				anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{},
			)
		}
	}()
	wg.Wait()
	h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	if h.promptCount.Load() < 1 {
		t.Fatal("expected at least one coordinator wake across concurrent deliveries")
	}
}

// Case C8: A new pending progress row committed to SQLite after the initial
// progress read and before or across idle-sleep installation aborts/cancels
// idle sleep and schedules a continuation turn.
func TestCaseC_ProgressVersionChangeAbortsIdleSleepAndSchedulesContinuation(t *testing.T) {
	for _, phase := range []string{"before_tx_verify", "after_register"} {
		t.Run(phase, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-prog-race-"+phase)
			h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
			h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

			// Seed session_progress at document_version = 1 with no pending rows.
			_, err := h.db.ExecContext(t.Context(),
				`INSERT INTO session_progress(session_id, workflow_run_id, updated_at, document_version, next_item_seq)
				 VALUES(?, 'run-1', '2026-12-12T20:48:00Z', 1, 2)`, h.sessionID)
			testutil.FailErr(t, "seed session_progress", err)

			var fired atomic.Bool
			h.loop.Waits.idleArmHook = func(p string) {
				if p != phase || !fired.CompareAndSwap(false, true) {
					return
				}
				// Commit a new pending row, advancing document_version to 2.
				_, execErr := h.db.ExecContext(t.Context(),
					`UPDATE session_progress SET document_version = 2, next_item_seq = 3 WHERE session_id = ?`, h.sessionID)
				if execErr != nil {
					t.Errorf("bump session_progress version: %v", execErr)
				}
				_, execErr = h.db.ExecContext(t.Context(),
					`INSERT INTO session_progress_items(session_id, item_id, ord, state, label)
					 VALUES(?, 'p2', 1, 'pending', 'New required check')`, h.sessionID)
				if execErr != nil {
					t.Errorf("insert pending progress row: %v", execErr)
				}
			}

			cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
				Origin:             TurnOriginHost,
				TurnID:             "turn-prog-race",
				RunID:              "run-1",
				ProgressSessionID:  h.sessionID,
				ProgressVersion:    1,
				HasProgressVersion: true,
			})
			if cont != UserTurnSettleOnQuiescence {
				t.Fatalf("continuation = %v, want UserTurnSettleOnQuiescence when progress version changed", cont)
			}
			if h.loop.Waits.IsSleeping(h.sessionID) {
				rec, _ := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				t.Fatalf("idle sleep must be aborted/canceled on progress version mismatch: %+v", rec)
			}
			testutil.WaitFor(t, "progress version race schedules next coordinator turn", func() bool {
				return h.promptCount.Load() == 1
			})
		})
	}
}

// Case C9: Liveness when ordinaryEligible is false and there is NO future
// worker event (no lease, no pending wake, no workflow obligation, no human
// hold): actually schedules bounded continuation turns and surfaces honest
// blockage after the unchanged-state bound (2) is exhausted.
func TestCaseC_LivenessWithoutFutureWorkerEventsAndBoundedHonestBlockage(t *testing.T) {
	h := newWholeSetHarness(t, "sess-liveness-no-worker")
	h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
	h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)

	var blockedCount atomic.Int32
	var blockedReason atomic.Value
	deps := loopDepsForTest()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{Known: true, Generation: 0}, nil
	}
	deps.OnSettlementBlocked = func(_ context.Context, _ string, reason string) {
		blockedCount.Add(1)
		blockedReason.Store(reason)
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		h.promptCount.Add(1)
		return &promptresult.Result{}, nil
	}
	h.loop.SetDeps(deps)

	facts := TurnSettlementFacts{
		Origin:               TurnOriginHost,
		TurnID:               "turn-pending-progress",
		RunID:                "run-1",
		OpenRequiredProgress: true,
		ProgressVersion:      1,
		HasProgressVersion:   true,
	}

	// Attempt 1 and Attempt 2 on unchanged pending progress: each schedules a real turn.
	for attempt := int32(1); attempt <= 2; attempt++ {
		cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
		if cont != UserTurnSettleOnQuiescence {
			t.Fatalf("attempt %d: continuation = %v, want UserTurnSettleOnQuiescence", attempt, cont)
		}
		if h.loop.Waits.IsSleeping(h.sessionID) {
			t.Fatalf("attempt %d: must not arm awaiting-user sleep with open required progress", attempt)
		}
		want := attempt
		testutil.WaitFor(t, "continuation turn runs", func() bool {
			return h.promptCount.Load() == want
		})
		h.loop.Turns.WaitForAsyncTurns(t.Context())
	}

	// Attempt 3 on the exact same unchanged state: exhausts bound and surfaces honest blockage.
	cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
	if cont != UserTurnSettled {
		t.Fatalf("attempt 3: continuation = %v, want UserTurnSettled (bounded honest blockage)", cont)
	}
	if blockedCount.Load() != 1 {
		t.Fatalf("OnSettlementBlocked count = %d, want 1", blockedCount.Load())
	}
	if got, _ := blockedReason.Load().(string); got != "bounded_continuation_exhausted" {
		t.Fatalf("blocked reason = %q, want bounded_continuation_exhausted", got)
	}
	if h.promptCount.Load() != 2 {
		t.Fatalf("prompts = %d, want 2 (no 3rd spin after exhaustion)", h.promptCount.Load())
	}
}

// Case C10: Transient read failure at OnTurnComplete recovers via bounded
// infrastructure retry and schedules the next turn; persistent read failure
// exhausts bounded recovery and surfaces a recoverable host failure.
func TestCaseC_TransientAndPersistentReadFailureLivenessAtSettlement(t *testing.T) {
	t.Run("transient read failure recovers and schedules next turn", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-transient-read")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		var reads atomic.Int32
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			if reads.Add(1) <= 2 {
				return workeroutcomes.ParentReading{}, errors.New("sqlite busy")
			}
			return workeroutcomes.ParentReading{Known: true, Generation: 1}, nil
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			h.promptCount.Add(1)
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)
		h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
		h.loop.Nudges.maxReadRetryAttempts = 4

		cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
			Origin: TurnOriginHost,
			TurnID: "turn-transient",
			RunID:  "run-1",
		})
		if cont != UserTurnSettleOnQuiescence {
			t.Fatalf("continuation = %v, want UserTurnSettleOnQuiescence", cont)
		}
		if h.loop.Waits.IsSleeping(h.sessionID) {
			t.Fatal("transient read failure must not fabricate idle sleep")
		}
		testutil.WaitFor(t, "recovered store schedules next coordinator turn", func() bool {
			return h.promptCount.Load() == 1
		})
	})

	t.Run("persistent read failure exhausts bounded recovery and surfaces host failure", func(t *testing.T) {
		h := newWholeSetHarness(t, "sess-persistent-read")
		h.loop.Subscriptions.SetClock(fakeProgramClock{h.clock})
		var exhausted atomic.Int32
		deps := loopDepsForTest()
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
		}
		deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{}, errors.New("database disk image malformed")
		}
		deps.OnReadRecoveryExhausted = func(context.Context, string, error) {
			exhausted.Add(1)
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			h.promptCount.Add(1)
			return &promptresult.Result{}, nil
		}
		h.loop.SetDeps(deps)
		h.loop.Nudges.retryBaseDelay = 5 * time.Millisecond
		h.loop.Nudges.maxReadRetryAttempts = 3

		cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
			Origin: TurnOriginHost,
			TurnID: "turn-persistent",
			RunID:  "run-1",
		})
		if cont != UserTurnSettleOnQuiescence {
			t.Fatalf("continuation = %v, want UserTurnSettleOnQuiescence", cont)
		}
		testutil.WaitFor(t, "persistent read failure exhausts recovery", func() bool {
			return exhausted.Load() == 1
		})
		if h.promptCount.Load() != 0 {
			t.Fatalf("prompts = %d on persistent read failure, want 0", h.promptCount.Load())
		}
		if h.loop.Waits.IsSleeping(h.sessionID) {
			t.Fatal("persistent read failure must not fabricate idle sleep")
		}
	})
}
