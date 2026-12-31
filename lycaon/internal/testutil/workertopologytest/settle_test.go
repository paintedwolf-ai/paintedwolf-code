package workertopologytest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubTopology struct {
	orchestration.TopologyWorkers
	dispatch func(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error)
	getUnit  func(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error)
}

func (s *stubTopology) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	return s.dispatch(ctx, batchID, unitID)
}

func (s *stubTopology) GetUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	return s.getUnit(ctx, batchID, unitID)
}

type stubQueue struct {
	worker.WorkerQueue
	claimNext func(ctx context.Context, req worker.ClaimRequest) (*api.WorkerTask, error)
	complete  func(ctx context.Context, task *api.WorkerTask, res api.WorkerResult) (bool, error)
	fail      func(ctx context.Context, task *api.WorkerTask, cause error) (bool, error)
}

func (s *stubQueue) ClaimNext(ctx context.Context, req worker.ClaimRequest) (*api.WorkerTask, error) {
	return s.claimNext(ctx, req)
}

func (s *stubQueue) Complete(ctx context.Context, task *api.WorkerTask, res api.WorkerResult) (bool, error) {
	return s.complete(ctx, task, res)
}

func (s *stubQueue) Fail(ctx context.Context, task *api.WorkerTask, cause error) (bool, error) {
	return s.fail(ctx, task, cause)
}

type stubTasks struct {
	worker.WorkerTasks
	byID map[string]*api.WorkerTask
}

func (s *stubTasks) Get(id string) (*api.WorkerTask, bool) {
	t, ok := s.byID[id]
	return t, ok
}

func TestDispatchAndSettleErrorPaths(t *testing.T) {
	ctx := t.Context()
	unit := &orchestration.TopologyUnit{ID: "u1", JobID: "j1"}
	tasks := &stubTasks{byID: map[string]*api.WorkerTask{"j1": {ID: "j1", ProjectID: "p1"}}}
	topo := &stubTopology{
		dispatch: func(context.Context, string, string) (*orchestration.TopologyUnit, error) { return unit, nil },
		getUnit:  func(context.Context, string, string) (*orchestration.TopologyUnit, error) { return unit, nil },
	}

	t.Run("dispatch_error", func(t *testing.T) {
		boom := errors.New("dispatch failed")
		badTopo := &stubTopology{dispatch: func(context.Context, string, string) (*orchestration.TopologyUnit, error) { return nil, boom }}
		if _, err := DispatchAndSettle(ctx, badTopo, &stubQueue{}, tasks, "b1", "u1", api.WorkerResult{}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})

	t.Run("missing_task", func(t *testing.T) {
		if _, err := DispatchAndSettle(ctx, topo, &stubQueue{}, &stubTasks{}, "b1", "u1", api.WorkerResult{}); err == nil {
			t.Fatal("expected error for missing task")
		}
	})

	t.Run("claim_error", func(t *testing.T) {
		boom := errors.New("claim failed")
		q := &stubQueue{claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) { return nil, boom }}
		if _, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{}); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})

	t.Run("claim_nil", func(t *testing.T) {
		q := &stubQueue{claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) { return nil, nil }}
		if _, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{}); err == nil {
			t.Fatal("expected error when queue returns nil")
		}
	})

	t.Run("claim_unexpected_job", func(t *testing.T) {
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
				return &api.WorkerTask{ID: "other"}, nil
			},
		}
		if _, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{}); err == nil {
			t.Fatal("expected error for unexpected claimed job")
		}
	})

	t.Run("settle_returns_false", func(t *testing.T) {
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) { return tasks.byID["j1"], nil },
			complete:  func(context.Context, *api.WorkerTask, api.WorkerResult) (bool, error) { return false, nil },
		}
		if _, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{Status: "complete"}); err == nil {
			t.Fatal("expected error when queue does not settle job")
		}
	})

	t.Run("fail_status_succeeds", func(t *testing.T) {
		var failed bool
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) { return tasks.byID["j1"], nil },
			fail: func(context.Context, *api.WorkerTask, error) (bool, error) {
				failed = true
				return true, nil
			},
		}
		got, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusFailed),
			Summary: "failed",
		})
		testutil.FailErr(t, "fail status settle", err)
		if !failed || got != unit {
			t.Fatalf("failed=%v got=%v", failed, got)
		}
	})
}

func TestDispatchAndSettleCrossClaimAndContextCancel(t *testing.T) {
	ctx := t.Context()
	tasks := &stubTasks{byID: map[string]*api.WorkerTask{
		"j0": {ID: "j0", ProjectID: "p1"},
		"j1": {ID: "j1", ProjectID: "p1"},
		"j2": {ID: "j2", ProjectID: "p1"},
	}}
	topo := &stubTopology{
		dispatch: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
			switch unitID {
			case "u1":
				return &orchestration.TopologyUnit{ID: "u1", JobID: "j1"}, nil
			case "u2":
				return &orchestration.TopologyUnit{ID: "u2", JobID: "j2"}, nil
			default:
				return nil, errors.New("unexpected unit")
			}
		},
		getUnit: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
			return &orchestration.TopologyUnit{ID: unitID}, nil
		},
	}

	type callResult struct {
		unit *orchestration.TopologyUnit
		err  error
	}

	runCrossClaim := func(t *testing.T, cancelFirst bool, j1Err error) (callResult, callResult) {
		t.Helper()
		ctx1, cancel1 := context.WithCancel(ctx)
		defer cancel1()

		j0Result := api.WorkerResult{Status: "complete", Summary: "result-j0"}
		j1Result := api.WorkerResult{Status: "complete", Summary: "result-j1"}
		j2Result := api.WorkerResult{Status: "complete", Summary: "result-j2"}

		j0Entered := make(chan struct{})
		releaseJ0 := make(chan struct{})
		j1Entered := make(chan struct{})
		releaseJ1 := make(chan struct{})
		var mu sync.Mutex
		claims := []*api.WorkerTask{tasks.byID["j0"], tasks.byID["j1"], tasks.byID["j2"]}
		completedResults := map[string]api.WorkerResult{}
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
				mu.Lock()
				defer mu.Unlock()
				next := claims[0]
				claims = claims[1:]
				return next, nil
			},
			complete: func(_ context.Context, task *api.WorkerTask, res api.WorkerResult) (bool, error) {
				mu.Lock()
				completedResults[task.ID] = res
				mu.Unlock()
				switch task.ID {
				case "j0":
					close(j0Entered)
					<-releaseJ0
					return true, nil
				case "j1":
					close(j1Entered)
					<-releaseJ1
					return j1Err == nil, j1Err
				default:
					return true, nil
				}
			},
		}

		// Seed a pending peer entry j0 so goroutine 1 claims j0 first and releases s.mu
		// while settling j0, allowing goroutine 2 to dispatch j2 and claim j1 without deadlock.
		s := acquireQueueSettler(q)
		defer releaseQueueSettler(q, s)
		s.mu.Lock()
		s.pending["j0"] = &pendingSettlement{result: j0Result, done: make(chan error, 1)}
		s.mu.Unlock()

		res1 := make(chan callResult, 1)
		res2 := make(chan callResult, 1)
		go func() {
			unit, err := DispatchAndSettle(ctx1, topo, q, tasks, "b1", "u1", j1Result)
			res1 <- callResult{unit: unit, err: err}
		}()
		<-j0Entered

		go func() {
			unit, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u2", j2Result)
			res2 <- callResult{unit: unit, err: err}
		}()
		<-j1Entered
		close(releaseJ0)

		var r1, r2 callResult
		if cancelFirst {
			cancel1()
			r1 = <-res1
			close(releaseJ1)
			r2 = <-res2
		} else {
			close(releaseJ1)
			r1 = <-res1
			r2 = <-res2
		}

		mu.Lock()
		defer mu.Unlock()
		for jobID, want := range map[string]api.WorkerResult{
			"j0": j0Result,
			"j1": j1Result,
			"j2": j2Result,
		} {
			if got, ok := completedResults[jobID]; !ok || !reflect.DeepEqual(got, want) {
				t.Fatalf("completedResults[%q] = %+v (present=%v), want %+v", jobID, got, ok, want)
			}
		}
		return r1, r2
	}

	t.Run("peer_settles_claimed_entry_successfully", func(t *testing.T) {
		r1, r2 := runCrossClaim(t, false, nil)
		testutil.FailErr(t, "u1", r1.err)
		testutil.FailErr(t, "u2", r2.err)
		if r1.unit == nil || r1.unit.ID != "u1" {
			t.Fatalf("u1 unit = %+v, want ID u1", r1.unit)
		}
		if r2.unit == nil || r2.unit.ID != "u2" {
			t.Fatalf("u2 unit = %+v, want ID u2", r2.unit)
		}
	})

	t.Run("peer_settles_claimed_entry_and_delivers_error", func(t *testing.T) {
		boom := errors.New("settle failed")
		r1, r2 := runCrossClaim(t, false, boom)
		if !errors.Is(r1.err, boom) {
			t.Fatalf("u1 err = %v, want %v", r1.err, boom)
		}
		if r1.unit != nil {
			t.Fatalf("u1 unit = %+v, want nil on error", r1.unit)
		}
		testutil.FailErr(t, "u2", r2.err)
		if r2.unit == nil || r2.unit.ID != "u2" {
			t.Fatalf("u2 unit = %+v, want ID u2", r2.unit)
		}
	})

	t.Run("peer_settles_claimed_entry_and_caller_cancels", func(t *testing.T) {
		r1, r2 := runCrossClaim(t, true, nil)
		if !errors.Is(r1.err, context.Canceled) {
			t.Fatalf("u1 err = %v, want context.Canceled", r1.err)
		}
		if r1.unit != nil {
			t.Fatalf("u1 unit = %+v, want nil on cancel", r1.unit)
		}
		testutil.FailErr(t, "u2", r2.err)
		if r2.unit == nil || r2.unit.ID != "u2" {
			t.Fatalf("u2 unit = %+v, want ID u2", r2.unit)
		}
	})
}
