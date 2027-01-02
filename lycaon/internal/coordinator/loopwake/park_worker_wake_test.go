package loopwake

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type detachableParkCall struct {
	parked      tools.ParkedProgram
	detached    atomic.Int32
	interrupted atomic.Int32
	delivered   chan bool
}

func (f *parkFixture) parkDetachable(t *testing.T, programID, handle, runningResult string, atHostWait, onWorkers bool) *detachableParkCall {
	t.Helper()
	call := &detachableParkCall{delivered: make(chan bool, 1)}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  parkSession,
			ProjectID:  testdbseed.DefaultProjectID,
			ToolCallID: "call-" + programID,
			Agent:      orchestration.ProfileCoordinator,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	parked, err := ProgramParking{Subscriptions: f.loop.Subscriptions}.ParkProgram(t.Context(), tctx, tools.ProgramPark{
		ProgramID:  programID,
		Reason:     "until [ -f index.html ]; do sleep 2; done; cat index.html",
		Claim:      func() bool { return true },
		AtHostWait: func() bool { return atHostWait },
		OnWorkers:  func() bool { return onWorkers },
		Detach: func(context.Context) (tools.PromotedProgram, error) {
			call.detached.Add(1)
			return tools.PromotedProgram{
				Handle: handle,
				Result: runningResult,
				Delivery: func(won bool) {
					call.delivered <- won
				},
			}, nil
		},
		Interrupt: func(context.Context) tools.ProgramReceipt {
			call.interrupted.Add(1)
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: `{"state":"interrupted"}`}
		},
	})
	testutil.FailErr(t, "park detachable program", err)
	call.parked = parked
	return call
}

func workerReading(gen int64, workers ...workeroutcomes.WorkerReading) workeroutcomes.ParentReading {
	return workeroutcomes.ParentReading{
		CoordinatorSessionID: parkSession,
		Known:                true,
		Generation:           gen,
		Workers:              workers,
	}
}

func TestTwoWorkersOneFinishesNoWakeSecondFinishesDetachesOnce(t *testing.T) {
	f := newParkFixture(t)
	const runningJSON = `{"program_id":"prog-loop","state":"running","handle":"cmd-7","chunks":[{"text":"waiting\n"}]}`

	// Two workers running when the coordinator's own program parks.
	f.workers = workerReading(1,
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateWorking, JobStatus: api.WorkerStatusRunning},
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "beta", JobID: "job-2"}, State: api.WorkerStateWorking, JobStatus: api.WorkerStatusRunning},
	)
	call := f.parkDetachable(t, "prog-loop", "cmd-7", runningJSON, false, false)

	// First worker finishes while second still runs: no wake, lease stays armed.
	f.workers = workerReading(2,
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "beta", JobID: "job-2"}, State: api.WorkerStateWorking, JobStatus: api.WorkerStatusRunning},
	)
	f.loop.Subscriptions.resolveOwedWait(t.Context(), parkSession, OwedResult{
		Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
	})
	f.loop.Turns.WaitForAsyncTurns(t.Context())
	if status, _ := f.lease(t, call.parked.LeaseID()); status != "armed" {
		t.Fatalf("after first worker finished, lease status = %q, want armed", status)
	}
	if call.detached.Load() != 0 || call.interrupted.Load() != 0 || len(f.resumed) != 0 {
		t.Fatalf("first worker finish woke parked program: detached=%d interrupted=%d resumed=%d", call.detached.Load(), call.interrupted.Load(), len(f.resumed))
	}

	// Second worker finishes: workers_idle is satisfied -> detach (never stop) and open one turn.
	f.workers = workerReading(3,
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "beta", JobID: "job-2"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
	)
	f.loop.Subscriptions.resolveOwedWait(t.Context(), parkSession, OwedResult{
		Wake: anchor.WorkerTaskFinished, Subject: "job-2", EndsWait: true, StartsTurn: true,
	})
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	if call.detached.Load() != 1 || call.interrupted.Load() != 0 {
		t.Fatalf("detached=%d interrupted=%d, want 1 and 0", call.detached.Load(), call.interrupted.Load())
	}
	if won := <-call.delivered; !won {
		t.Fatal("detach delivery callback received won=false, want true")
	}
	status, winner := f.lease(t, call.parked.LeaseID())
	if status != "resolved" || winner.Outcome != awaitstore.OutcomeRunning || winner.Handle != "cmd-7" {
		t.Fatalf("lease status=%q winner=%+v, want resolved running cmd-7", status, winner)
	}
	if len(f.resumed) != 1 {
		t.Fatalf("resumed turns = %d, want 1", len(f.resumed))
	}
	delivery := <-f.resumed
	text := WaitEndedText(delivery.Condition)
	for _, want := range []string{"Wait ended before program_done (running)", "Your workers are done", "`cmd-7`", runningJSON} {
		if !strings.Contains(text, want) {
			t.Errorf("wake text missing %q:\n%s", want, text)
		}
	}
}

func TestBlockedWorkersDetachParkedOwnProgramWithSpecificNotice(t *testing.T) {
	cases := []struct {
		name        string
		reading     workeroutcomes.ParentReading
		wake        anchor.ID
		subject     string
		wantStrings []string
	}{
		{
			name: "second_worker_asks_decision",
			reading: workerReading(2,
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "beta", JobID: "job-2"}, State: api.WorkerStateAsking, JobStatus: api.WorkerStatusRunning},
			),
			wake:        anchor.WorkerTaskFinished,
			subject:     "job-2",
			wantStrings: []string{"Worker beta is waiting for your decision.", "`cmd-9`"},
		},
		{
			name: "failed_prerequisite_blocks_dependent",
			reading: workerReading(2,
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateFailed, JobStatus: api.WorkerStatusFailed},
				workeroutcomes.WorkerReading{
					Key:          workeroutcomes.WorkerRoundKey{WorkerName: "beta", JobID: "job-2"},
					State:        api.WorkerStateWaiting,
					Prerequisite: workeroutcomes.PrerequisiteState{ActionableFailure: true},
				},
			),
			wake:        anchor.WorkerPrerequisiteBlocked,
			subject:     "job-2",
			wantStrings: []string{"Worker beta is blocked on a failed prerequisite", "`cmd-9`"},
		},
		{
			name: "unreadable_instructions",
			reading: workerReading(2,
				workeroutcomes.WorkerReading{
					Key:    workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"},
					State:  api.WorkerStateRecovering,
					Reason: workerstate.ReasonUnreadable,
				},
			),
			wake:        anchor.WorkerTaskFinished,
			subject:     "job-1",
			wantStrings: []string{"Worker alpha cannot continue because its instructions could not be read", "`cmd-9`"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkFixture(t)
			const runningJSON = `{"program_id":"prog-blocked","state":"running","handle":"cmd-9","chunks":[{"text":"out\n"}]}`
			f.workers = tc.reading
			call := f.parkDetachable(t, "prog-blocked", "cmd-9", runningJSON, false, false)

			f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
				wake: tc.wake, legID: tc.subject, completingJobID: tc.subject, seq: 1,
			})
			f.loop.Turns.WaitForAsyncTurns(t.Context())

			if call.detached.Load() != 1 || call.interrupted.Load() != 0 {
				t.Fatalf("detached=%d interrupted=%d, want 1 and 0", call.detached.Load(), call.interrupted.Load())
			}
			if len(f.resumed) != 1 {
				t.Fatalf("resumed turns = %d, want 1", len(f.resumed))
			}
			text := WaitEndedText((<-f.resumed).Condition)
			for _, want := range append(tc.wantStrings, runningJSON) {
				if !strings.Contains(text, want) {
					t.Errorf("wake text missing %q:\n%s", want, text)
				}
			}
		})
	}
}

func TestParkedProgramAtHostWaitIsUntouchedByFinishedOrAskingWorkers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reading   workeroutcomes.ParentReading
		needsDec  bool
		onWorkers bool
	}{
		{
			name: "wait_on_records_when_workers_finish",
			reading: workerReading(2,
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
			),
		},
		{
			name: "wait_on_job_when_worker_asks",
			reading: workerReading(2,
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateAsking, JobStatus: api.WorkerStatusRunning},
			),
			needsDec: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkFixture(t)
			f.workers = tc.reading
			call := f.parkDetachable(t, "prog-wait", "cmd-wait", `{"state":"running"}`, true, tc.onWorkers)

			f.loop.Subscriptions.resolveOwedWait(t.Context(), parkSession, OwedResult{
				Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
			})
			env := anchor.Envelope{}
			if tc.needsDec {
				env.WithWorkerDecision(api.WorkerDecisionRequest{Question: "Proceed?"}, "alpha")
			}
			f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
				wake: anchor.WorkerTaskFinished, legID: "job-1", completingJobID: "job-1", seq: 1, env: env,
			})
			f.loop.Turns.WaitForAsyncTurns(t.Context())

			if status, _ := f.lease(t, call.parked.LeaseID()); status != "armed" {
				t.Fatalf("host wait lease status = %q, want armed", status)
			}
			if call.detached.Load() != 0 || call.interrupted.Load() != 0 || len(f.resumed) != 0 {
				t.Fatalf("host wait was touched: detached=%d interrupted=%d resumed=%d", call.detached.Load(), call.interrupted.Load(), len(f.resumed))
			}
		})
	}
}

func TestOpenPersonQuestionApprovalAndGateProtectParkedProgram(t *testing.T) {
	for _, tc := range []struct {
		name string
		wf   workflowFixtureSource
	}{
		{
			name: "open_person_question",
			wf: StubLoopWF{
				run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning},
				vars: map[string]any{"pending_user_input": map[string]any{"question": "Ship?"}},
			},
		},
		{
			name: "open_human_approval",
			wf: humanApprovalParkWF{
				StubLoopWF: StubLoopWF{
					run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning},
				},
				awaiting: true,
			},
		},
		{
			name: "open_workflow_gate",
			wf: StubLoopWF{
				run:                &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning},
				hostObligationHeld: true,
				hostObligationKind: "workflow_gate",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newParkFixture(t)
			deps := loopDepsSnapshotForTest(f.loop)
			deps.WorkflowSource = workflowFixturePorts(tc.wf)
			f.loop.SetDeps(deps)
			f.workers = workerReading(2,
				workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
			)
			call := f.parkDetachable(t, "prog-held", "cmd-held", `{"state":"running"}`, false, false)

			f.loop.Subscriptions.resolveOwedWait(t.Context(), parkSession, OwedResult{
				Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
			})
			f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
				wake: anchor.WorkerTaskFinished, legID: "job-1", completingJobID: "job-1", seq: 1,
			})
			f.loop.Turns.WaitForAsyncTurns(t.Context())

			if status, _ := f.lease(t, call.parked.LeaseID()); status != "armed" {
				t.Fatalf("protected lease status = %q, want armed", status)
			}
			if call.detached.Load() != 0 || call.interrupted.Load() != 0 || len(f.resumed) != 0 {
				t.Fatalf("protected hold was bypassed: detached=%d interrupted=%d resumed=%d", call.detached.Load(), call.interrupted.Load(), len(f.resumed))
			}
		})
	}
}

func TestWorkerDeliversBeforeProgramParksOpensOneTurnWhenTurnEnds(t *testing.T) {
	f := newParkFixture(t)
	var owedOpen atomic.Bool
	owedOpen.Store(true)
	var promptTurns atomic.Int32

	deps := loopDepsSnapshotForTest(f.loop)
	deps.OwedResults = func(context.Context, string) ([]OwedResult, error) {
		if !owedOpen.Load() {
			return nil, nil
		}
		return []OwedResult{{
			Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
		}}, nil
	}
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		promptTurns.Add(1)
		owedOpen.Store(false)
		return &promptresult.Result{}, nil
	}
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		owedOpen.Store(false)
		f.resumed <- delivery
		return &promptresult.Result{}, nil
	}
	f.loop.SetDeps(deps)

	// Coordinator turn starts and runs the command inline.
	endTurn := f.loop.Admission.BeginPromptExecution(t.Context(), parkSession)

	// Worker delivers BEFORE the command parks.
	f.workers = workerReading(2,
		workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
	)
	f.loop.Owed.Ask(t.Context(), parkSession)

	// Command now parks while the worker's result is already owed.
	const runningJSON = `{"program_id":"prog-order-a","state":"running","handle":"cmd-11","chunks":[{"text":"polling\n"}]}`
	call := f.parkDetachable(t, "prog-order-a", "cmd-11", runningJSON, false, false)

	// Coordinator turn finishes; BeginPromptExecution's release runs Owed.Ask + schedulePendingDrain.
	endTurn()
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	if call.detached.Load() != 1 || call.interrupted.Load() != 0 {
		t.Fatalf("detached=%d interrupted=%d, want 1 and 0", call.detached.Load(), call.interrupted.Load())
	}
	if len(f.resumed) != 1 || promptTurns.Load() != 0 {
		t.Fatalf("resumed=%d promptTurns=%d, want exactly 1 resumed turn and 0 extra prompt turns", len(f.resumed), promptTurns.Load())
	}
	text := WaitEndedText((<-f.resumed).Condition)
	if !strings.Contains(text, "Your workers are done") || !strings.Contains(text, "`cmd-11`") || !strings.Contains(text, runningJSON) {
		t.Fatalf("unexpected wake text:\n%s", text)
	}
}

func TestRestartWithParkedLeaseAndOwedWorkerOpensOneTurn(t *testing.T) {
	t.Run("armed_parked_lease_at_restart", func(t *testing.T) {
		before := newParkFixture(t)
		before.workers = workerReading(2,
			workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
		)
		before.parkDetachable(t, "prog-restart-1", "cmd-r1", `{"state":"running"}`, false, false)

		after := newParkFixtureOn(t, before.database)
		after.workers = before.workers
		var owedOpen atomic.Bool
		owedOpen.Store(true)
		var promptTurns atomic.Int32
		deps := loopDepsSnapshotForTest(after.loop)
		deps.OwedResults = func(context.Context, string) ([]OwedResult, error) {
			if !owedOpen.Load() {
				return nil, nil
			}
			return []OwedResult{{Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true}}, nil
		}
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			promptTurns.Add(1)
			owedOpen.Store(false)
			return &promptresult.Result{}, nil
		}
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			owedOpen.Store(false)
			after.resumed <- delivery
			return &promptresult.Result{}, nil
		}
		after.loop.SetDeps(deps)
		after.loop.Subscriptions.SetLostProgramResult(func(context.Context, string, string, json.RawMessage) (tools.ProgramReceipt, error) {
			return tools.ProgramReceipt{State: api.CommandProgramStateInterrupted, Result: `{"state":"interrupted"}`}, nil
		})

		testutil.FailErr(t, "recover leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
		after.loop.Owed.Ask(t.Context(), parkSession)
		after.loop.Turns.WaitForAsyncTurns(t.Context())

		if len(after.resumed) != 1 || promptTurns.Load() != 0 {
			t.Fatalf("resumed=%d promptTurns=%d, want 1 resumed turn and 0 extra turns", len(after.resumed), promptTurns.Load())
		}
	})

	t.Run("detached_undelivered_lease_at_restart", func(t *testing.T) {
		before := newParkFixture(t)
		before.workers = workerReading(2,
			workeroutcomes.WorkerReading{Key: workeroutcomes.WorkerRoundKey{WorkerName: "alpha", JobID: "job-1"}, State: api.WorkerStateDelivered, JobStatus: api.WorkerStatusComplete},
		)
		// Block RunWaitResume before crash so the detached lease stays resolved with resume_delivered=0.
		depsBefore := loopDepsSnapshotForTest(before.loop)
		depsBefore.RunWaitResume = nil
		before.loop.SetDeps(depsBefore)
		const runningJSON = `{"program_id":"prog-restart-2","state":"running","handle":"cmd-r2"}`
		call := before.parkDetachable(t, "prog-restart-2", "cmd-r2", runningJSON, false, false)
		before.loop.Subscriptions.resolveOwedWait(t.Context(), parkSession, OwedResult{
			Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
		})
		before.loop.Turns.WaitForAsyncTurns(t.Context())
		if call.detached.Load() != 1 {
			t.Fatalf("detached=%d, want 1", call.detached.Load())
		}

		after := newParkFixtureOn(t, before.database)
		after.workers = before.workers
		var owedOpen atomic.Bool
		owedOpen.Store(true)
		var promptTurns atomic.Int32
		depsAfter := loopDepsSnapshotForTest(after.loop)
		depsAfter.OwedResults = func(context.Context, string) ([]OwedResult, error) {
			if !owedOpen.Load() {
				return nil, nil
			}
			return []OwedResult{{Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true}}, nil
		}
		depsAfter.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			promptTurns.Add(1)
			owedOpen.Store(false)
			return &promptresult.Result{}, nil
		}
		depsAfter.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			owedOpen.Store(false)
			after.resumed <- delivery
			return &promptresult.Result{}, nil
		}
		after.loop.SetDeps(depsAfter)

		testutil.FailErr(t, "recover leases", RecoverWaitLeases(t.Context(), after.loop.Subscriptions, after.store))
		after.loop.Owed.Ask(t.Context(), parkSession)
		after.loop.Turns.WaitForAsyncTurns(t.Context())

		if len(after.resumed) != 1 || promptTurns.Load() != 0 {
			t.Fatalf("resumed=%d promptTurns=%d, want 1 resumed turn and 0 extra turns", len(after.resumed), promptTurns.Load())
		}
		text := WaitEndedText((<-after.resumed).Condition)
		if !strings.Contains(text, "Your workers are done") || !strings.Contains(text, "`cmd-r2`") || !strings.Contains(text, runningJSON) {
			t.Fatalf("replayed wake text unexpected:\n%s", text)
		}
	})
}
