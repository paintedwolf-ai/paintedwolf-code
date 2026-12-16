package loopwake

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type wholeSetHarness struct {
	t         *testing.T
	db        *db.Store
	awaitDB   *awaitstore.Store
	watchDB   *watch.Store
	loop      *LoopEngine
	reg       *tools.DefaultRegistry
	clock     *testutil.FakeClock
	sessionID string
	projectID string
	deps      LoopDeps

	mu          sync.Mutex
	reading     workeroutcomes.ParentReading
	readErr     error
	onRead      func(attempt int)
	readCount   int
	resumes     []WaitDelivery
	resumeCh    chan WaitDelivery
	failureCh   chan RecoveredWaitFailure
	promptCount atomic.Int32
}

func newWholeSetHarness(t *testing.T, sessionID string) *wholeSetHarness {
	t.Helper()
	database := testdbfixture.Open(t, "loopwake_whole_set.db")
	testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
	clock := testutil.NewFakeClock(time.Date(2026, 12, 12, 20, 48, 0, 0, time.UTC))
	h := &wholeSetHarness{
		t:         t,
		db:        database,
		awaitDB:   &awaitstore.Store{DB: database},
		watchDB:   watch.NewStore(database, clock),
		loop:      NewLoopEngine(),
		reg:       tools.NewDefaultRegistry(),
		clock:     clock,
		sessionID: sessionID,
		projectID: testdbseed.DefaultProjectID,
		reading:   workeroutcomes.ParentReading{ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: sessionID, Known: true},
		resumeCh:  make(chan WaitDelivery, 8),
		failureCh: make(chan RecoveredWaitFailure, 8),
	}
	deps := loopDepsForTest()
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
	})
	deps.GetSession = func(_ context.Context, id string) (*api.Session, error) {
		return &api.Session{ID: id, ProjectID: h.projectID, Status: api.SessionStatusIdle}, nil
	}
	deps.ParentWorkerReading = func(_ context.Context, _ *api.Session) (workeroutcomes.ParentReading, error) {
		h.mu.Lock()
		h.readCount++
		n := h.readCount
		hook := h.onRead
		h.mu.Unlock()
		if hook != nil {
			hook(n)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.reading, h.readErr
	}
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		h.mu.Lock()
		h.resumes = append(h.resumes, delivery)
		h.mu.Unlock()
		if delivery.Admitted != nil {
			_ = delivery.Admitted()
		}
		h.resumeCh <- delivery
		return &promptresult.Result{}, nil
	}
	deps.OnRecoveredWaitFailure = func(_ context.Context, failure RecoveredWaitFailure) error {
		h.failureCh <- failure
		return nil
	}
	deps.RunPrompt = func(_ context.Context, _ HostWakeActionableInput) (*promptresult.Result, error) {
		h.promptCount.Add(1)
		return &promptresult.Result{}, nil
	}
	deps.WorkerName = func(_ context.Context, jobID string) string {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.reading.Workers {
			if w.Key.JobID == jobID {
				return w.Key.WorkerName
			}
		}
		return ""
	}
	h.deps = deps
	h.loop.SetDeps(deps)
	err := RegisterWaitTool(h.reg, h.loop.Subscriptions, WaitToolDeps{
		Store:          h.awaitDB,
		Watches:        h.watchDB,
		RuntimeContext: t.Context(),
		WorkerKnown:    func(context.Context, string, string) bool { return true },
	})
	testutil.FailErr(t, "RegisterWaitTool", err)
	return h
}

func (h *wholeSetHarness) bumpGen() int64 {
	h.t.Helper()
	tx, err := h.db.BeginTx(h.t.Context(), nil)
	testutil.FailErr(h.t, "BeginTx", err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(h.t.Context(), `UPDATE sessions SET worker_generation = worker_generation + 1 WHERE id = ?`, h.sessionID)
	testutil.FailErr(h.t, "bump generation", err)
	gen, err := awaitstore.ParentGenerationFromTx(h.t.Context(), tx, h.sessionID)
	testutil.FailErr(h.t, "ParentGenerationFromTx", err)
	testutil.FailErr(h.t, "Commit", tx.Commit())
	return gen
}

func (h *wholeSetHarness) setWorkflow(source *WorkflowDomains) {
	h.deps.WorkflowSource = source
	h.loop.SetDeps(h.deps)
}

func (h *wholeSetHarness) setReading(r workeroutcomes.ParentReading, err error) {
	h.mu.Lock()
	h.reading = r
	h.readErr = err
	h.mu.Unlock()
}

func (h *wholeSetHarness) callWait(args map[string]any) (WaitToolResult, error) {
	out, err := h.reg.Run(h.t.Context(), "wait", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  h.sessionID,
			ProjectID:  h.projectID,
			ToolCallID: "call-wait",
			Agent:      "coordinator",
		},
	})
	if err != nil {
		return WaitToolResult{}, err
	}
	var res WaitToolResult
	testutil.FailErr(h.t, "unmarshal wait result", json.Unmarshal([]byte(out), &res))
	return res, nil
}

func parkedWorkerReading(parentID, name, jobID string) workeroutcomes.WorkerReading {
	return workeroutcomes.WorkerReading{
		Key:       workeroutcomes.WorkerRoundKey{ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: parentID, WorkerID: "w-" + name, WorkerName: name, Ordinal: 1, JobID: jobID},
		State:     workerstate.Working,
		Reason:    workerstate.ReasonParked,
		JobStatus: api.WorkerStatusWaiting,
		Parked:    true,
	}
}

func idleWorkerReading(parentID, name, jobID, outcome string) workeroutcomes.WorkerReading {
	return workeroutcomes.WorkerReading{
		Key:           workeroutcomes.WorkerRoundKey{ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: parentID, WorkerID: "w-" + name, WorkerName: name, Ordinal: 1, JobID: jobID},
		State:         workerstate.Idle,
		JobStatus:     api.WorkerStatusComplete,
		OutcomeStatus: outcome,
		Accounted:     true,
		Reusable:      true,
	}
}

func TestImmediateWaitAllWorkersIdleTruthfulCases(t *testing.T) {
	t.Run("incident_seven_workers_six_done_one_parked_parks", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-inc7")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete"),
				idleWorkerReading(h.sessionID, "rev-2", "job-2", "partial"),
				idleWorkerReading(h.sessionID, "rev-3", "job-3", "partial"),
				idleWorkerReading(h.sessionID, "rev-4", "job-4", "partial"),
				idleWorkerReading(h.sessionID, "rev-5", "job-5", "partial"),
				idleWorkerReading(h.sessionID, "rev-6", "job-6", "partial"),
				parkedWorkerReading(h.sessionID, "rev-C5-C6-C7", "job-7"),
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
			"reason":     "wait for all 7 workers",
		})
		testutil.FailErr(t, "wait all_workers_idle", err)
		if res.Status != "parked" || res.LeaseID == "" {
			t.Fatalf("status=%q lease=%q, want parked with armed lease while 7th worker is parked", res.Status, res.LeaseID)
		}
	})

	t.Run("c4_already_parked_only_remaining_worker_parks", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-c4")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				parkedWorkerReading(h.sessionID, "rev-C4", "job-c4"),
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
			"reason":     "wait for C4",
		})
		testutil.FailErr(t, "wait C4", err)
		if res.Status != "parked" || res.LeaseID == "" {
			t.Fatalf("status=%q lease=%q, want parked for already-parked C4 child", res.Status, res.LeaseID)
		}
	})

	t.Run("asking_worker_interrupts_with_decision_reason", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-ask")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				parkedWorkerReading(h.sessionID, "rev-parked", "job-parked"),
				{
					Key:             workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-ask", WorkerName: "rev-ask", Ordinal: 1, JobID: "job-ask"},
					State:           workerstate.Asking,
					DecisionPending: true,
				},
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "wait asking", err)
		if res.Status != workerDecisionNeededKind {
			t.Fatalf("status=%q, want %q (never all_workers_idle or parked)", res.Status, workerDecisionNeededKind)
		}
		if len(res.Conditions) != 1 || res.Conditions[0].Outcome != string(workeroutcomes.WaitInterruptDecision) {
			t.Fatalf("conditions=%+v, want outcome %q", res.Conditions, workeroutcomes.WaitInterruptDecision)
		}
		if _, armed, _ := h.awaitDB.ForSession(t.Context(), h.sessionID); armed {
			t.Fatal("must not arm a lease when a worker decision is pending")
		}
	})

	t.Run("held_dependent_with_failed_producer_surfaces_prerequisite_action", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-prereq")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				{
					Key:   workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-dep", WorkerName: "consumer-1", Ordinal: 1, JobID: "job-dep"},
					State: workerstate.Waiting,
					Prerequisite: workeroutcomes.PrerequisiteState{
						Held:              true,
						HasActiveProducer: false,
						ActionableFailure: true,
					},
				},
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "wait prerequisite", err)
		if res.Status != string(workeroutcomes.WaitInterruptPrerequisiteAction) {
			t.Fatalf("status=%q, want %q", res.Status, workeroutcomes.WaitInterruptPrerequisiteAction)
		}
		if len(res.Conditions) != 1 || res.Conditions[0].Outcome != string(workeroutcomes.WaitInterruptPrerequisiteAction) {
			t.Fatalf("conditions=%+v, want prerequisite_action_required", res.Conditions)
		}
	})

	t.Run("read_error_or_torn_read_never_satisfies_or_arms", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-err")
		wantErr := &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownReadFailed,
			SessionID: h.sessionID,
			Detail:    "torn read",
			Err:       workeroutcomes.ErrTornWorkerRead,
		}
		h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: wantErr}, wantErr)

		_, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		if err == nil {
			t.Fatal("expected typed read error, got nil")
		}
		if _, ok := workeroutcomes.IsReadUnknown(err); !ok {
			t.Fatalf("err=%v, want *workeroutcomes.ReadUnknownError", err)
		}
		if _, armed, _ := h.awaitDB.ForSession(t.Context(), h.sessionID); armed {
			t.Fatal("must not arm a lease on unknown worker state")
		}
	})

	t.Run("truthful_idle_copy_replaces_pending_or_running_text", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-idle")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete"),
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "wait idle", err)
		if res.Status != "all_workers_idle" {
			t.Fatalf("status=%q, want all_workers_idle", res.Status)
		}
		if res.Reason != allWorkersIdleSatisfiedReport {
			t.Fatalf("reason=%q, want %q", res.Reason, allWorkersIdleSatisfiedReport)
		}
	})
}

func TestSevenWorkerIncidentLifecycleAndSingleWholeSetWinner(t *testing.T) {
	h := newWholeSetHarness(t, "parent-inc-life")
	gen := h.bumpGen()
	workers := []workeroutcomes.WorkerReading{
		idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete"),
		idleWorkerReading(h.sessionID, "rev-2", "job-2", "partial"),
		idleWorkerReading(h.sessionID, "rev-3", "job-3", "partial"),
		idleWorkerReading(h.sessionID, "rev-4", "job-4", "partial"),
		idleWorkerReading(h.sessionID, "rev-5", "job-5", "partial"),
		{
			Key:                 workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-6", WorkerName: "rev-6", Ordinal: 1, JobID: "job-6"},
			State:               workerstate.Delivered,
			JobStatus:           api.WorkerStatusComplete,
			OutcomeStatus:       "partial",
			DeliveryOutstanding: true,
			PendingDeliveryJobs: []string{"job-6"},
		},
		parkedWorkerReading(h.sessionID, "rev-7", "job-7"),
	}
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
		Workers:             workers,
		PendingDeliveryJobs: []string{"job-6"},
	}, nil)

	res, err := h.callWait(map[string]any{
		"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		"timeout_ms": 1800000,
		"reason":     "wait for all 7",
	})
	testutil.FailErr(t, "arm wait", err)
	if res.Status != "parked" {
		t.Fatalf("status=%q, want parked", res.Status)
	}

	// Force the 6th runnable publication while the 7th worker is still parked.
	h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-6")
	active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
	testutil.FailErr(t, "ForSession after job-6", err)
	if !ok || active.ID != res.LeaseID {
		t.Fatalf("lease must remain armed while 7th worker is parked; got active=%v id=%q", ok, active.ID)
	}
	if !h.loop.Waits.IsSleeping(h.sessionID) {
		t.Fatal("sleep projection must stay armed while 7th worker is parked")
	}

	// Now resume and deliver the 7th worker (job-7 publishing, job-6 already delivered).
	gen2 := h.bumpGen()
	workers[5].State = workerstate.Idle
	workers[5].DeliveryOutstanding = false
	workers[5].PendingDeliveryJobs = nil
	workers[6] = workeroutcomes.WorkerReading{
		Key:                 workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-7", WorkerName: "rev-7", Ordinal: 1, JobID: "job-7"},
		State:               workerstate.Delivered,
		JobStatus:           api.WorkerStatusComplete,
		OutcomeStatus:       "partial",
		DeliveryOutstanding: true,
		PendingDeliveryJobs: []string{"job-7"},
	}
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
		Workers:             workers,
		PendingDeliveryJobs: []string{"job-7"},
	}, nil)

	// Race two concurrent publishers for job-7: exactly one whole-set wake can win.
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-7")
		}()
	}
	close(start)
	wg.Wait()

	select {
	case delivery := <-h.resumeCh:
		if delivery.LeaseID != res.LeaseID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
			t.Fatalf("unexpected delivery: %+v", delivery)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for whole-set wake delivery")
	}
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	h.mu.Lock()
	gotResumes := len(h.resumes)
	h.mu.Unlock()
	if gotResumes != 1 {
		t.Fatalf("resumes = %d, want exactly 1", gotResumes)
	}
}

func TestGenerationRaceOnArmAndWinnerCommit(t *testing.T) {
	t.Run("winner_commit_rolls_back_when_new_ordinal_admitted_concurrently", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-race-ordinal")
		gen1 := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen1, Known: true,
			Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "w1", "job-1")},
		}, nil)
		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "arm lease", err)

		// First read sees job-1 finishing (would satisfy at gen1), but before
		// SettleLeaseIfGeneration commits, a new ordinal (job-2) bumps gen1 -> gen2!
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen1, Known: true,
			Workers:             []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "w1", "job-1", "complete")},
			PendingDeliveryJobs: []string{"job-1"},
		}, nil)
		h.mu.Lock()
		h.readCount = 0
		h.onRead = func(attempt int) {
			if attempt == 1 {
				gen2 := h.bumpGen()
				h.mu.Lock()
				h.reading = workeroutcomes.ParentReading{
					ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
					Workers: []workeroutcomes.WorkerReading{
						parkedWorkerReading(h.sessionID, "w1", "job-2"), // new ordinal admitted!
					},
				}
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-1")
		active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
		testutil.FailErr(t, "ForSession", err)
		if !ok || active.ID != res.LeaseID {
			t.Fatalf("lease must stay armed after concurrent new ordinal; got active=%v id=%q", ok, active.ID)
		}
	})

	t.Run("arm_rolls_back_and_recomputes_when_last_worker_finishes_concurrently", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-race-arm")
		gen1 := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen1, Known: true,
			Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "w1", "job-1")},
		}, nil)
		h.mu.Lock()
		h.readCount = 0
		h.onRead = func(attempt int) {
			if attempt == 1 {
				// Simulate worker finishing right after ReadParent returns gen1, before ArmIfGeneration runs.
				gen2 := h.bumpGen()
				h.mu.Lock()
				h.reading = workeroutcomes.ParentReading{
					ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
					Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "w1", "job-1", "complete")},
				}
				h.mu.Unlock()
			}
		}
		h.mu.Unlock()

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "wait race arm", err)
		if res.Status != "all_workers_idle" {
			t.Fatalf("status=%q, want immediate all_workers_idle after generation mismatch retry", res.Status)
		}
		if _, armed, _ := h.awaitDB.ForSession(t.Context(), h.sessionID); armed {
			t.Fatal("stale lease must not remain armed after arm rollback")
		}
	})

	t.Run("pending_terminal_delivery_for_other_job_blocks_exclusion", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-pending-del")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				idleWorkerReading(h.sessionID, "w1", "job-1", "complete"),
				idleWorkerReading(h.sessionID, "w2", "job-2", "complete"),
			},
			PendingDeliveryJobs: []string{"job-1", "job-2"},
		}, nil)
		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "arm lease", err)
		if res.Status != "parked" {
			t.Fatalf("status=%q, want parked while deliveries are pending", res.Status)
		}

		// Publishing job-1 excludes only job-1; job-2 delivery is still pending.
		h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-1")
		active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
		testutil.FailErr(t, "ForSession", err)
		if !ok || active.ID != res.LeaseID {
			t.Fatalf("lease must stay armed while job-2 delivery is still pending")
		}
	})
}

func TestRecoverWaitLeasesWholeSetTruthfulness(t *testing.T) {
	t.Run("parked_worker_keeps_recovered_lease_armed", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-parked")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-C4", "job-c4")},
		}, nil)
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait for C4",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
		testutil.FailErr(t, "ForSession", err)
		if !ok || active.ID != lease.ID {
			t.Fatalf("recovered lease must stay armed while C4 is parked; active=%v id=%q", ok, active.ID)
		}
		if !h.loop.Waits.IsSleeping(h.sessionID) {
			t.Fatal("sleep must be re-armed on recovery")
		}
	})

	t.Run("finished_while_down_settles_recovered_lease_once", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-done")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete")},
		}, nil)
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		select {
		case delivery := <-h.resumeCh:
			if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
				t.Fatalf("unexpected recovery delivery: %+v", delivery)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for recovered whole-set delivery")
		}
	})
}

func TestRecoverWaitLeasesWholeSetBoundedRecheck(t *testing.T) {
	t.Run("transient_unknown_then_settled_with_no_later_events", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-transient")
		h.loop.Subscriptions.recoveredRecheckBaseDelay = 5 * time.Millisecond
		gen := h.bumpGen()
		unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "transient busy"}
		h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)
		h.mu.Lock()
		h.readCount = 0
		h.onRead = func(attempt int) {
			if attempt == 2 {
				// Store recovers on second attempt with no subsequent worker events.
				h.setReading(workeroutcomes.ParentReading{
					ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
					Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete")},
				}, nil)
			}
		}
		h.mu.Unlock()
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		select {
		case delivery := <-h.resumeCh:
			if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
				t.Fatalf("unexpected recovery delivery: %+v", delivery)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bounded recheck to settle recovered all_workers_idle lease")
		}
	})

	t.Run("persistent_unknown_exhausts_without_reporting_satisfaction", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-err")
		h.loop.Subscriptions.recoveredRecheckBaseDelay = 5 * time.Millisecond
		unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "db busy"}
		h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		select {
		case failure := <-h.failureCh:
			if failure.LeaseID != lease.ID {
				t.Fatalf("leaseID = %q, want %q", failure.LeaseID, lease.ID)
			}
			if failure.ProjectID != h.projectID {
				t.Fatalf("projectID = %q, want %q", failure.ProjectID, h.projectID)
			}
			if failure.Condition.Outcome == "satisfied" {
				t.Fatalf("persistent unknown must NEVER report satisfied: %+v", failure.Condition)
			}
			if failure.Condition.Outcome != string(workeroutcomes.WaitInterruptUnknown) || failure.Condition.Code != workerStateUnknownCode {
				t.Fatalf("unexpected exhaustion condition: %+v", failure.Condition)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for bounded recovery recheck exhaustion")
		}
		h.mu.Lock()
		gotResumes := len(h.resumes)
		h.mu.Unlock()
		if gotResumes != 0 {
			t.Fatalf("RunWaitResume calls = %d, want 0 (never launch a model on unknown exhaustion)", gotResumes)
		}
	})

	t.Run("repeated_generation_conflicts_recheck_and_settle_cleanly", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-genconflict")
		h.loop.Subscriptions.recoveredRecheckBaseDelay = 5 * time.Millisecond
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-1", "job-1", "complete")},
		}, nil)
		h.mu.Lock()
		h.readCount = 0
		h.onRead = func(attempt int) {
			if attempt <= maxGenerationCommitAttempts {
				// Bump DB generation on every initial recovery attempt so the
				// synchronous loop exhausts and schedules bounded recheck.
				nextGen := h.bumpGen()
				h.mu.Lock()
				h.reading.Generation = nextGen - 1 // stale by 1 during initial attempts
				h.mu.Unlock()
				return
			}
			// Stabilize on the first background recheck attempt with no later events.
			tx, err := h.db.BeginTx(t.Context(), nil)
			if err == nil {
				cur, gErr := awaitstore.ParentGenerationFromTx(t.Context(), tx, h.sessionID)
				_ = tx.Rollback()
				if gErr == nil {
					h.mu.Lock()
					h.reading.Generation = cur
					h.mu.Unlock()
				}
			}
		}
		h.mu.Unlock()
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		select {
		case delivery := <-h.resumeCh:
			if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
				t.Fatalf("unexpected recovery delivery after generation conflicts: %+v", delivery)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for bounded recheck after generation conflicts")
		}
	})

	t.Run("unrelated_lease_unaffected_during_recovery", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-unrelated")
		unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, SessionID: h.sessionID, Detail: "db busy"}
		h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "timer"}},
			Reason:     "pure timer wait",
		})
		testutil.FailErr(t, "Arm timer lease", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
		testutil.FailErr(t, "ForSession timer lease", err)
		if !ok || active.ID != lease.ID {
			t.Fatalf("unrelated timer lease must stay armed; active=%v id=%q", ok, active.ID)
		}
		h.mu.Lock()
		reads := h.readCount
		h.mu.Unlock()
		if reads != 0 {
			t.Fatalf("WholeSetWait reads = %d, want 0 for unrelated timer lease", reads)
		}
	})
}

func TestWatchSelectionAndAllWorkersIdleAgreement(t *testing.T) {
	h := newWholeSetHarness(t, "parent-watch-agree")
	gen := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
		Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-C4", "job-c4")},
	}, nil)

	reg, err := h.watchDB.Register(t.Context(), watch.RegisterRequest{
		Owner:      watch.Owner{ProjectID: h.projectID, SessionID: h.sessionID},
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-1"}}},
		ExpiresAt:  h.clock.Now().Add(5 * time.Minute),
	})
	testutil.FailErr(t, "register watch", err)

	// Combined watch + all_workers_idle while C4 is parked must park (never falsely satisfy).
	res, err := h.callWait(map[string]any{
		"conditions": []any{
			map[string]any{"kind": "watch_match", "handles": []any{reg.Handle}},
			map[string]any{"kind": "all_workers_idle"},
		},
		"timeout_ms": 60000,
	})
	testutil.FailErr(t, "wait watch+all_workers_idle", err)
	if res.Status != "parked" {
		t.Fatalf("status=%q, want parked when C4 is parked", res.Status)
	}

	// Asking worker interrupts combined watch+all_workers_idle immediately with decision reason.
	gen2 := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
		Workers: []workeroutcomes.WorkerReading{
			{
				Key:             workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-ask", WorkerName: "rev-ask", Ordinal: 1, JobID: "job-ask"},
				State:           workerstate.Asking,
				DecisionPending: true,
			},
		},
	}, nil)
	resDec, err := h.callWait(map[string]any{
		"conditions": []any{
			map[string]any{"kind": "watch_match", "handles": []any{reg.Handle}},
			map[string]any{"kind": "all_workers_idle"},
		},
		"timeout_ms": 60000,
	})
	testutil.FailErr(t, "wait watch+asking", err)
	if resDec.Status != workerDecisionNeededKind {
		t.Fatalf("status=%q, want %q", resDec.Status, workerDecisionNeededKind)
	}
}

func TestDeferredWakeDrainRespectsParkedAndInterrupts(t *testing.T) {
	h := newWholeSetHarness(t, "parent-drain")
	gen := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
		Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-C4", "job-c4")},
	}, nil)

	h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts=%d, want 0 while C4 is parked", got)
	}

	// Once C4 finishes, deferred drain runs cleanly.
	gen2 := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
		Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-C4", "job-c4", "partial")},
	}, nil)
	h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-c4")
	h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
	testutil.WaitFor(t, "deferred wake drains after C4 finishes", func() bool { return h.promptCount.Load() >= 1 })
}

func TestHostWakeActionableNeverConsumesWakeOnUnknownStateRead(t *testing.T) {
	actionable := BuildHostWakeActionable(HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) {
			return []api.Message{{Role: api.MessageRoleUser, Content: "do work"}}, nil
		},
		GetSession: func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{WorkerReadUnknown: true}
		},
	})
	got := actionable(t.Context(), HostWakeActionableInput{
		SessionID:       "parent-unk",
		Wake:            anchor.WorkerTaskFinished,
		CompletingJobID: "job-1",
	})
	if got != api.WakeReasonLookupFailed {
		t.Fatalf("reason = %q, want %q on WorkerReadUnknown", got, api.WakeReasonLookupFailed)
	}
}
