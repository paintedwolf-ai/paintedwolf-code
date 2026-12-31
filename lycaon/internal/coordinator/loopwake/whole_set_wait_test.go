package loopwake

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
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
	admitErrs   []error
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
		watchDB:   watch.NewStore(database, clock, watch.ProjectRootAuthority(database)),
		loop:      NewLoopEngine(),
		reg:       tools.NewDefaultRegistry(),
		clock:     clock,
		sessionID: sessionID,
		projectID: testdbseed.DefaultProjectID,
		reading:   workeroutcomes.ParentReading{ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: sessionID, Known: true},
		resumeCh:  make(chan WaitDelivery, 8),
		failureCh: make(chan RecoveredWaitFailure, 8),
	}
	t.Cleanup(func() { h.loop.ForgetSession(context.Background(), sessionID) })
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
		if delivery.Admitted == nil {
			err := errors.New("missing Admitted callback on WaitDelivery")
			h.mu.Lock()
			h.admitErrs = append(h.admitErrs, err)
			h.mu.Unlock()
			return nil, err
		}
		if err := delivery.Admitted(); err != nil {
			h.mu.Lock()
			h.admitErrs = append(h.admitErrs, err)
			h.mu.Unlock()
			return nil, err
		}
		h.mu.Lock()
		h.resumes = append(h.resumes, delivery)
		h.mu.Unlock()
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
	deps.WorkerName = func(_ context.Context, jobID string) (string, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, w := range h.reading.Workers {
			if w.Key.JobID == jobID {
				return w.Key.WorkerName, nil
			}
		}
		return "", nil
	}
	h.deps = deps
	h.loop.SetDeps(deps)
	err := RegisterWaitTool(h.reg, h.loop.Subscriptions, WaitToolDeps{
		Store:          h.awaitDB,
		WaitReports:    workeroutcomes.WaitReports{InstructionsUnreadable: "failure-detail", AllIdle: "idle-detail", DecisionPending: "decision-detail", PrerequisiteAction: "prerequisite-detail", RecoveryRequired: "repair-detail", DispatchedFinished: "finished-detail"},
		Watches:        h.watchDB,
		RuntimeContext: t.Context(),
		WorkerKnown:    func(context.Context, string, string) (bool, error) { return true, nil },
	})
	testutil.FailErr(t, "RegisterWaitTool", err)
	return h
}

// trackOwed gives the harness loop a ledger of owed results.
func (h *wholeSetHarness) trackOwed() *owedLedger {
	owed := trackOwed(&h.deps)
	h.loop.SetDeps(h.deps)
	return owed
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
		State:     api.WorkerStateWorking,
		Reason:    workerstate.ReasonParked,
		JobStatus: api.WorkerStatusWaiting,
		Parked:    true,
	}
}

func idleWorkerReading(parentID, name, jobID, outcome string) workeroutcomes.WorkerReading {
	return workeroutcomes.WorkerReading{
		Key:           workeroutcomes.WorkerRoundKey{ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: parentID, WorkerID: "w-" + name, WorkerName: name, Ordinal: 1, JobID: jobID},
		State:         api.WorkerStateIdle,
		JobStatus:     api.WorkerStatusComplete,
		OutcomeStatus: outcome,
		Accounted:     true,
		Reusable:      true,
	}
}

func TestImmediateWaitAllWorkersIdleTruthfulCases(t *testing.T) {
	t.Run("only_remaining_worker_parked_parks", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-only-parked")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{
				parkedWorkerReading(h.sessionID, "rev-parked", "job-parked"),
			},
		}, nil)

		res, err := h.callWait(map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
			"timeout_ms": 60000,
		})
		testutil.FailErr(t, "wait only parked worker", err)
		if res.Status != "parked" || res.LeaseID == "" {
			t.Fatalf("status=%q lease=%q, want parked while the only worker is parked", res.Status, res.LeaseID)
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
					State:           api.WorkerStateAsking,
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
		if len(res.Conditions) != 1 || res.Conditions[0].Outcome != awaitstore.Outcome(workeroutcomes.WaitInterruptDecision) {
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
					State: api.WorkerStateWaiting,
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
		if len(res.Conditions) != 1 || res.Conditions[0].Outcome != awaitstore.Outcome(workeroutcomes.WaitInterruptPrerequisiteAction) {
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
		if res.Reason != h.loop.Subscriptions.waitReports.AllIdle {
			t.Fatalf("reason=%q, want %q", res.Reason, h.loop.Subscriptions.waitReports.AllIdle)
		}
	})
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

// A request can show the last result before its delivery is acknowledged. The
// acknowledgement still ends a wait for the whole set, and only then.
func TestShownResultStillEndsWholeSetWait(t *testing.T) {
	h := newWholeSetHarness(t, "parent-shown-before-delivery")
	h.deps.JobOwed = func(context.Context, string, string) (bool, error) { return true, nil }
	h.loop.SetDeps(h.deps)
	first := idleWorkerReading(h.sessionID, "w1", "job-1", "complete")
	reading := workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: h.bumpGen(), Known: true,
		Workers:             []workeroutcomes.WorkerReading{first, parkedWorkerReading(h.sessionID, "w2", "job-2")},
		PendingDeliveryJobs: []string{"job-1"},
	}
	h.setReading(reading, nil)
	res, err := h.callWait(map[string]any{
		"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		"timeout_ms": 60000,
	})
	testutil.FailErr(t, "arm lease", err)
	h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-1")
	active, armed, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
	testutil.FailErr(t, "read wait beside a running worker", err)
	if !armed || active.ID != res.LeaseID {
		t.Fatalf("wait ended while job-2 was running: armed=%v lease=%q", armed, active.ID)
	}

	reading.Generation = h.bumpGen()
	reading.Workers = []workeroutcomes.WorkerReading{first, idleWorkerReading(h.sessionID, "w2", "job-2", "complete")}
	reading.PendingDeliveryJobs = []string{"job-2"}
	h.setReading(reading, nil)
	h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-2")
	resumed := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.resumes)
	}
	testutil.WaitFor(t, "the finished set ends the wait", func() bool { return resumed() > 0 })
	h.loop.Turns.WaitForAsyncTurns(t.Context())
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.resumes) != 1 || h.resumes[0].Condition.Kind != string(WaitTriggerAllWorkersIdle) {
		t.Fatalf("resumes = %+v, want one for the finished set", h.resumes)
	}
}

func TestRecoverWaitLeasesWholeSetTruthfulness(t *testing.T) {
	t.Run("parked_worker_keeps_recovered_lease_armed", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-parked")
		gen := h.bumpGen()
		h.setReading(workeroutcomes.ParentReading{
			ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
			Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-parked", "job-parked")},
		}, nil)
		lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
			SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
			Deadline:   time.Now().UTC().Add(10 * time.Minute),
			Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
			Reason:     "wait for the parked worker",
		})
		testutil.FailErr(t, "Arm", err)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		active, ok, err := h.awaitDB.ForSession(t.Context(), h.sessionID)
		testutil.FailErr(t, "ForSession", err)
		if !ok || active.ID != lease.ID {
			t.Fatalf("recovered lease must stay armed while the worker is parked; active=%v id=%q", ok, active.ID)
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
		delivery := testutil.Receive(t, "recovered whole-set delivery", h.resumeCh)
		if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
			t.Fatalf("unexpected recovery delivery: %+v", delivery)
		}
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		h.mu.Lock()
		admitErrs := append([]error(nil), h.admitErrs...)
		h.mu.Unlock()
		if len(admitErrs) != 0 {
			t.Fatalf("delivery admission errors = %v, want none", admitErrs)
		}
		if pending, err := h.awaitDB.PendingAgentResumes(t.Context()); err != nil || len(pending) != 0 {
			t.Fatalf("acknowledged delivery is still pending: %+v err=%v", pending, err)
		}
		// Repeat recovery must not replay an already acknowledged delivery.
		testutil.FailErr(t, "repeat RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		h.mu.Lock()
		gotResumes := len(h.resumes)
		h.mu.Unlock()
		if gotResumes != 1 {
			t.Fatalf("resumes after repeat recovery = %d, want 1", gotResumes)
		}
	})
}

func TestRecoverWaitLeasesWholeSetAsksAgain(t *testing.T) {
	t.Run("transient_unknown_then_settled_with_no_later_events", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-transient")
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
		lease := h.armWholeSetWait(t)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		h.pass()
		delivery := testutil.Receive(t, "delivery after the pass", h.resumeCh)
		if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
			t.Fatalf("unexpected recovery delivery: %+v", delivery)
		}
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		h.mu.Lock()
		admitErrs := append([]error(nil), h.admitErrs...)
		h.mu.Unlock()
		if len(admitErrs) != 0 {
			t.Fatalf("delivery admission errors = %v, want none", admitErrs)
		}
		if pending, err := h.awaitDB.PendingAgentResumes(t.Context()); err != nil || len(pending) != 0 {
			t.Fatalf("acknowledged delivery is still pending: %+v err=%v", pending, err)
		}
		// Durable acknowledgment must prevent duplicate replay on repeat recovery.
		testutil.FailErr(t, "repeat RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		h.loop.Turns.WaitForAsyncTurns(t.Context())
		h.mu.Lock()
		gotResumes := len(h.resumes)
		h.mu.Unlock()
		if gotResumes != 1 {
			t.Fatalf("resumes after repeat recovery = %d, want 1", gotResumes)
		}
	})

	t.Run("state_that_needs_repair_ends_the_wait_as_unknown", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-err")
		unk := &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownRecoveryRequired, SessionID: h.sessionID}
		h.setReading(workeroutcomes.ParentReading{Known: false, Unknown: unk}, unk)
		lease := h.armWholeSetWait(t)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		h.pass()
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
			if failure.Condition.Outcome != awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown) || failure.Condition.Code != workerStateUnknownCode {
				t.Fatalf("unexpected condition: %+v", failure.Condition)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for the recovered wait to end")
		}
		h.mu.Lock()
		gotResumes := len(h.resumes)
		h.mu.Unlock()
		if gotResumes != 0 {
			t.Fatalf("RunWaitResume calls = %d, want 0 (never launch a model on unknown state)", gotResumes)
		}
	})

	t.Run("repeated_generation_conflicts_recheck_and_settle_cleanly", func(t *testing.T) {
		h := newWholeSetHarness(t, "parent-rec-genconflict")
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
				// synchronous loop gives up and leaves the wait to the pass.
				nextGen := h.bumpGen()
				h.mu.Lock()
				h.reading.Generation = nextGen - 1 // stale by 1 during initial attempts
				h.mu.Unlock()
				return
			}
			// Stabilize on the pass with no later events.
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
		lease := h.armWholeSetWait(t)

		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(t.Context(), h.loop.Subscriptions, h.awaitDB))
		h.pass()
		select {
		case delivery := <-h.resumeCh:
			if delivery.LeaseID != lease.ID || delivery.Condition.Kind != "all_workers_idle" || delivery.Condition.Outcome != "satisfied" {
				t.Fatalf("unexpected recovery delivery after generation conflicts: %+v", delivery)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for the pass after generation conflicts")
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

// armWholeSetWait arms a wait for every worker of the session.
func (h *wholeSetHarness) armWholeSetWait(t *testing.T) awaitstore.Lease {
	t.Helper()
	lease, err := h.awaitDB.Arm(t.Context(), awaitstore.Lease{
		SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator",
		Deadline:   time.Now().UTC().Add(10 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}},
		Reason:     "wait",
	})
	testutil.FailErr(t, "Arm", err)
	return lease
}

func TestWatchSelectionAndAllWorkersIdleAgreement(t *testing.T) {
	h := newWholeSetHarness(t, "parent-watch-agree")
	gen := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen, Known: true,
		Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-parked", "job-parked")},
	}, nil)

	reg := h.registerProcessWatch(t)

	// Combined watch + all_workers_idle while the worker is parked must park (never falsely satisfy).
	res, err := h.callWait(map[string]any{
		"conditions": []any{
			map[string]any{"kind": "watch_match", "handles": []any{reg.Handle}},
			map[string]any{"kind": "all_workers_idle"},
		},
		"timeout_ms": 60000,
	})
	testutil.FailErr(t, "wait watch+all_workers_idle", err)
	if res.Status != "parked" {
		t.Fatalf("status=%q, want parked when the worker is parked", res.Status)
	}

	// Asking worker interrupts combined watch+all_workers_idle immediately with decision reason.
	gen2 := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
		Workers: []workeroutcomes.WorkerReading{
			{
				Key:             workeroutcomes.WorkerRoundKey{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, WorkerID: "w-ask", WorkerName: "rev-ask", Ordinal: 1, JobID: "job-ask"},
				State:           api.WorkerStateAsking,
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
		Workers: []workeroutcomes.WorkerReading{parkedWorkerReading(h.sessionID, "rev-parked", "job-parked")},
	}, nil)

	h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts=%d, want 0 while the worker is parked", got)
	}

	// Once the parked worker finishes, deferred drain runs cleanly.
	gen2 := h.bumpGen()
	h.setReading(workeroutcomes.ParentReading{
		ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Generation: gen2, Known: true,
		Workers: []workeroutcomes.WorkerReading{idleWorkerReading(h.sessionID, "rev-parked", "job-parked", "partial")},
	}, nil)
	h.loop.Cycles.OnWorkerCycleTerminal(t.Context(), h.sessionID, "job-parked")
	h.loop.Nudges.DrainPending(t.Context(), h.sessionID)
	testutil.WaitFor(t, "deferred wake drains after the parked worker finishes", func() bool { return h.promptCount.Load() >= 1 })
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
			return surface.ImplementSessionState{WorkersUnread: errors.New("worker read failed")}
		},
	})
	got, _ := actionable(t.Context(), HostWakeActionableInput{
		SessionID:       "parent-unk",
		Wake:            anchor.WorkerTaskFinished,
		CompletingJobID: "job-1",
	})
	if got != api.WakeReasonLookupFailed {
		t.Fatalf("reason = %q, want %q on WorkerReadUnknown", got, api.WakeReasonLookupFailed)
	}
}

func TestUnreadableInstructionsInterruptWholeSetWait(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "immediate"
		if restart {
			name = "recovered"
		}
		t.Run(name, func(t *testing.T) {
			h := newWholeSetHarness(t, "parent-unreadable")
			ctx := t.Context()
			args := map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}, "timeout_ms": 60000}
			read := workeroutcomes.ParentReading{Known: true, Generation: h.bumpGen(), ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Workers: []workeroutcomes.WorkerReading{
				{Key: workeroutcomes.WorkerRoundKey{WorkerName: "reader", JobID: "queued"}, State: api.WorkerStateRecovering, Reason: workerstate.ReasonUnreadable, Queued: true, RoundOpen: true},
				{Key: workeroutcomes.WorkerRoundKey{WorkerName: "writer", JobID: "running"}, State: api.WorkerStateWorking},
			}}
			h.setReading(read, nil)
			var winner awaitstore.Condition
			if restart {
				lease, err := h.awaitDB.Arm(ctx, awaitstore.Lease{SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator", Deadline: time.Now().UTC().Add(10 * time.Minute), Conditions: []awaitstore.Condition{{Kind: "all_workers_idle"}}, Reason: "wait"})
				testutil.FailErr(t, "arm", err)
				testutil.FailErr(t, "recover", RecoverWaitLeases(ctx, h.loop.Subscriptions, h.awaitDB))
				delivery := testutil.Receive(t, "recovered wait", h.resumeCh)
				if delivery.LeaseID != lease.ID {
					t.Fatalf("delivery=%+v", delivery)
				}
				winner = delivery.Condition
			} else {
				result, err := h.callWait(args)
				testutil.FailErr(t, "wait", err)
				if len(result.Conditions) != 1 || result.Status != string(workeroutcomes.WaitInterruptInstructions) {
					t.Fatalf("wait=%+v", result)
				}
				winner = result.Conditions[0]
			}
			if winner.Report != "failure-detail" || !strings.Contains(WaitEndedText(winner), winner.Report) || !strings.Contains(WaitEndedText(winner), "reader") {
				t.Fatalf("missing wait details: %+v", winner)
			}
			if !conditionDependsOnWorkerGeneration(winner) || winner.Outcome != awaitstore.Outcome(workeroutcomes.WaitInterruptInstructions) || len(winner.Handles) != 1 || winner.Handles[0] != "reader" {
				t.Fatalf("winner=%+v", winner)
			}
			read.Generation = h.bumpGen()
			read.Workers = read.Workers[1:]
			h.setReading(read, nil)
			result, err := h.callWait(args)
			testutil.FailErr(t, "wait for writer", err)
			if result.Status != "parked" || result.LeaseID == "" {
				t.Fatalf("writer wait=%+v", result)
			}
		})
	}
}

func TestWaitSelectionAcrossWorkerTransitions(t *testing.T) {
	next := func(name string) any {
		cond := map[string]any{"kind": string(WaitTriggerNextWorkerDone)}
		if name != "" {
			cond["handles"] = []any{name}
		}
		return cond
	}
	all := map[string]any{"kind": string(WaitTriggerAllWorkersIdle)}
	for _, sub := range []struct {
		name         string
		raw          []any
		selects, all bool
	}{
		{"named", []any{next("reader")}, true, false},
		{"other", []any{next("writer")}, false, false},
		{"any", []any{next("")}, true, false},
		{"union", []any{next("writer"), next("")}, true, false},
		{"all", []any{all}, true, true},
		{"both", []any{next("writer"), all}, true, true},
	} {
		for _, stage := range []string{"direct", "live", "recovered"} {
			for _, disposition := range []string{"damaged", "prerequisite", "finished", "decision"} {
				t.Run(sub.name+"/"+stage+"/"+disposition, func(t *testing.T) {
					h := newWholeSetHarness(t, "parent-selection")
					ctx := t.Context()
					h.setWorkflow(workflowFixturePorts(StubLoopWF{run: &api.WorkflowRun{ID: "work", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"}, vars: map[string]any{"coordinator_batch": map[string]any{"phase": batch.PhaseDispatch, "seq": 1}}}))
					reader := idleWorkerReading(h.sessionID, "reader", "current", "complete")
					want := string(workeroutcomes.WaitInterruptInstructions)
					switch disposition {
					case "damaged":
						reader.State, reader.Reason, reader.Queued, reader.JobStatus = api.WorkerStateRecovering, workerstate.ReasonUnreadable, true, api.WorkerStatusPending
						reader.RoundOpen = true
					case "prerequisite":
						reader.State, reader.JobStatus = api.WorkerStateWaiting, api.WorkerStatusHeld
						reader.Prerequisite = workeroutcomes.PrerequisiteState{Held: true, ActionableFailure: true}
						want = string(workeroutcomes.WaitInterruptPrerequisiteAction)
					case "decision":
						reader.State, reader.JobStatus = api.WorkerStateAsking, api.WorkerStatusHeld
						want = workerDecisionNeededKind
					case "finished":
						want = string(WaitTriggerNextWorkerDone)
						if sub.all {
							want = string(WaitTriggerAllWorkersIdle)
						}
					}
					read := workeroutcomes.ParentReading{Known: true, Generation: h.bumpGen(), ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Workers: []workeroutcomes.WorkerReading{reader}}
					if !sub.selects || disposition != "finished" || sub.name == "named" {
						read.Workers = append(read.Workers, parkedWorkerReading(h.sessionID, "writer", "other"))
					}
					if !sub.selects && disposition != "decision" {
						want = ""
					}
					h.setReading(read, nil)
					selection, err := resolveConditions(sub.raw)
					testutil.FailErr(t, "selection", err)
					var got string
					switch stage {
					case "direct":
						result, err := h.callWait(map[string]any{"conditions": sub.raw, "timeout_ms": 60000})
						testutil.FailErr(t, "wait", err)
						if result.Status != "parked" {
							got = result.Status
						}
					case "live":
						in := waitMatchInput{Wake: anchor.WorkerTaskFinished, WholeSet: read.WholeSetWait(""), hasGeneration: true, WorkerHandles: selection.WorkerHandles}
						if disposition == "finished" {
							in.Worker = "reader"
							in.CompletingJobID = "current"
						}
						if winner, ok := waitConditionForWake(selection.Triggers, in); ok {
							got = winner.Kind
						}
					case "recovered":
						_, err := h.awaitDB.Arm(ctx, awaitstore.Lease{SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator", Deadline: time.Now().UTC().Add(10 * time.Minute), Conditions: selection.Conditions, Reason: "wait"})
						testutil.FailErr(t, "arm", err)
						testutil.FailErr(t, "recover", RecoverWaitLeases(ctx, h.loop.Subscriptions, h.awaitDB))
						_, active, err := h.awaitDB.ForSession(ctx, h.sessionID)
						testutil.FailErr(t, "active lease", err)
						if !active {
							got = testutil.Receive(t, "recovered wait", h.resumeCh).Condition.Kind
						}
					}
					if got != want {
						t.Fatalf("winning condition = %q, want %q (empty keeps the wait)", got, want)
					}
				})
			}
		}
	}
}

func TestProcessAlternativesKeepUnfilteredSubscription(t *testing.T) {
	selection, err := resolveConditions([]any{map[string]any{"kind": "process_done", "handles": []any{"one"}}, map[string]any{"kind": "process_done"}})
	testutil.FailErr(t, "selection", err)
	triggers, restored := triggersFromConditions(selection.Conditions)
	for _, handles := range [][]string{selection.ProcessHandles, restored} {
		if !waitEventMatches(triggers, waitMatchInput{Wake: anchor.ProcessFinished, Subject: "other", ProcessHandles: handles}) {
			t.Fatalf("process alternative suppressed by %v", handles)
		}
	}
}

func TestNamedWaitUsesOnlyItsCurrentRound(t *testing.T) {
	w := workerSubscription([]WaitTrigger{WaitTriggerNextWorkerDone}, []string{"reader"})
	reader := parkedWorkerReading("parent", "reader", "new")
	reader.Key.Ordinal = 2
	reader.LatestResultOrdinal, reader.LatestResultJobID = 1, "old"
	read := workeroutcomes.ParentReading{Known: true, Workers: []workeroutcomes.WorkerReading{reader}}
	judge := func(in *waitMatchInput, want string) {
		t.Helper()
		matched, ok := w.condition(read.WholeSetWait(""), workeroutcomes.WaitReports{}, in)
		if ok != (want != "") || matched.Kind != want {
			t.Fatalf("condition=%+v matched=%v want=%q on %+v", matched, ok, want, read.Workers)
		}
	}
	judge(nil, "")
	judge(&waitMatchInput{hasGeneration: true, Worker: "reader", CompletingJobID: "old"}, "")
	read.Workers[0] = idleWorkerReading("parent", "reader", "new", "complete")
	read.Workers[0].DeliveryOutstanding = true
	read.PendingDeliveryJobs = []string{"new"}
	judge(nil, "")
	judge(&waitMatchInput{Worker: "reader", CompletingJobID: "new"}, "")
	judge(&waitMatchInput{hasGeneration: true, Worker: "reader", CompletingJobID: "new"}, string(WaitTriggerNextWorkerDone))
	read.Workers[0].DeliveryOutstanding = false
	read.PendingDeliveryJobs = nil
	judge(nil, string(WaitTriggerNextWorkerDone))
	judge(&waitMatchInput{hasGeneration: true, Worker: "reader", CompletingJobID: "old"}, "")
	read.Workers = []workeroutcomes.WorkerReading{
		{Key: workeroutcomes.WorkerRoundKey{WorkerName: "other"}, State: api.WorkerStateRecovering, Reason: workerstate.ReasonUnreadable, Queued: true, RoundOpen: true},
		{Key: reader.Key, State: api.WorkerStateWaiting, Prerequisite: workeroutcomes.PrerequisiteState{Held: true, ActionableFailure: true}},
	}
	judge(nil, string(workeroutcomes.WaitInterruptPrerequisiteAction))
}

func TestWorkerWaitBeforeWriterDispatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source *WorkflowDomains
		worker bool
		want   string
	}{
		{"read worker", nil, true, string(workeroutcomes.WaitInterruptInstructions)},
		{"not yet dispatched", nil, false, "parked"},
		{"pending question", pendingAskIdleWaitLoopDeps().WorkflowSource, true, "parked"},
		{"closed", workflowFixturePorts(closedBatchLoopWF(1)), true, "parked"},
	} {
		for _, stage := range []string{"admit", "restart", "resume"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				h := newWholeSetHarness(t, "read-only")
				ctx := t.Context()
				if tc.source != nil {
					h.setWorkflow(tc.source)
				}
				r := workeroutcomes.ParentReading{Known: true, Generation: h.bumpGen(), CoordinatorSessionID: h.sessionID, ProjectID: h.projectID}
				if tc.worker {
					r.Workers = []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerName: "reader", JobID: "blocked"}, State: api.WorkerStateRecovering, Reason: workerstate.ReasonUnreadable, Queued: true, RoundOpen: true}}
				}
				h.setReading(r, nil)
				got := "parked"
				if stage != "admit" {
					_, err := h.awaitDB.Arm(ctx, awaitstore.Lease{SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator", Deadline: time.Now().UTC().Add(10 * time.Minute), Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}}, Reason: "wait"})
					testutil.FailErr(t, "arm", err)
				}
				if stage == "restart" {
					testutil.FailErr(t, "recover", RecoverWaitLeases(ctx, h.loop.Subscriptions, h.awaitDB))
					_, active, err := h.awaitDB.ForSession(ctx, h.sessionID)
					testutil.FailErr(t, "lease", err)
					if !active {
						got = testutil.Receive(t, "recovered wait", h.resumeCh).Condition.Kind
					}
				} else {
					args := map[string]any{"conditions": []any{map[string]any{"kind": string(WaitTriggerNextWorkerDone)}}}
					if stage == "resume" {
						testutil.FailErr(t, "interrupt", h.awaitDB.RetireSession(ctx, h.sessionID, "interrupted", "test"))
						args = map[string]any{"resume": true}
					}
					result, err := h.callWait(args)
					testutil.FailErr(t, "wait", err)
					got = result.Status
				}
				if got != tc.want {
					t.Fatalf("wait = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

type waitWorkflowFailure struct {
	StubLoopWF
	active, varsErr error
}

func (w waitWorkflowFailure) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return w.run, w.active
}
func (w waitWorkflowFailure) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, w.varsErr
}

func TestWorkflowReadFailureDoesNotAdmitOrSettleWait(t *testing.T) {
	unread := errors.New("workflow unavailable")
	for _, source := range []struct {
		name    string
		failure waitWorkflowFailure
	}{
		{"run", waitWorkflowFailure{active: unread}},
		{"scaffold", waitWorkflowFailure{StubLoopWF: StubLoopWF{run: &api.WorkflowRun{ID: "work", Status: api.WorkflowRunStatusRunning}}, varsErr: unread}},
	} {
		for _, stage := range []string{"direct", "watch", "recovered"} {
			t.Run(source.name+"/"+stage, func(t *testing.T) {
				h := newWholeSetHarness(t, "unknown")
				h.setWorkflow(workflowFixturePorts(source.failure))
				ctx := t.Context()
				if stage == "recovered" {
					lease, err := h.awaitDB.Arm(ctx, awaitstore.Lease{SessionID: h.sessionID, ProjectID: h.projectID, ProfileID: "coordinator", Deadline: time.Now().UTC().Add(10 * time.Minute), Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerAllWorkersIdle)}}, Reason: "wait"})
					testutil.FailErr(t, "arm", err)
					status, err := reconcileRecoveredWholeSetLease(ctx, h.loop.Subscriptions, h.awaitDB, lease, []WaitTrigger{WaitTriggerAllWorkersIdle})
					if !errors.Is(err, unread) || status != recoveredWholeSetNeedsRecheck {
						t.Fatalf("recovery=%v err=%v", status, err)
					}
				} else {
					conditions := []any{map[string]any{"kind": "all_workers_idle"}}
					if stage == "watch" {
						conditions = append(conditions, map[string]any{"kind": "watch_match", "handles": []any{h.registerProcessWatch(t).Handle}})
					}
					if result, err := h.callWait(map[string]any{"conditions": conditions}); !errors.Is(err, unread) {
						t.Fatalf("result=%+v err=%v", result, err)
					}
				}
				_, active, err := h.awaitDB.ForSession(ctx, h.sessionID)
				testutil.FailErr(t, "lease", err)
				if active != (stage == "recovered") {
					t.Fatalf("workflow failure changed active wait %v", active)
				}
			})
		}
	}
}

func (h *wholeSetHarness) registerProcessWatch(t *testing.T) watch.RegisterReceipt {
	t.Helper()
	reg, err := h.watchDB.Register(t.Context(), watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: h.projectID, SessionID: h.sessionID},
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-1"}}},
		ExpiresAt:  h.clock.Now().Add(5 * time.Minute),
	})
	testutil.FailErr(t, "register watch", err)
	return reg
}
