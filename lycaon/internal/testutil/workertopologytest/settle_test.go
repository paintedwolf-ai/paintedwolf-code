package workertopologytest

import (
	"context"
	"errors"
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
		"j1": {ID: "j1", ProjectID: "p1"},
		"j2": {ID: "j2", ProjectID: "p1"},
	}}

	t.Run("peer_settles_claimed_entry_and_delivers_error", func(t *testing.T) {
		boom := errors.New("settle failed")
		var mu sync.Mutex
		dispatched := 0
		bothDispatched := make(chan struct{})
		claims := []*api.WorkerTask{tasks.byID["j2"], tasks.byID["j1"]}
		topo := &stubTopology{
			dispatch: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
				mu.Lock()
				dispatched++
				if dispatched == 2 {
					close(bothDispatched)
				}
				mu.Unlock()
				if unitID == "u1" {
					return &orchestration.TopologyUnit{ID: "u1", JobID: "j1"}, nil
				}
				return &orchestration.TopologyUnit{ID: "u2", JobID: "j2"}, nil
			},
			getUnit: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
				return &orchestration.TopologyUnit{ID: unitID}, nil
			},
		}
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
				<-bothDispatched
				mu.Lock()
				defer mu.Unlock()
				next := claims[0]
				claims = claims[1:]
				return next, nil
			},
			complete: func(_ context.Context, task *api.WorkerTask, _ api.WorkerResult) (bool, error) {
				if task.ID == "j2" {
					return false, boom
				}
				return true, nil
			},
		}

		errCh := make(chan error, 2)
		go func() {
			_, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{Status: "complete"})
			errCh <- err
		}()
		go func() {
			_, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u2", api.WorkerResult{Status: "complete"})
			errCh <- err
		}()
		errs := []error{<-errCh, <-errCh}
		if !((errs[0] == nil && errors.Is(errs[1], boom)) || (errors.Is(errs[0], boom) && errs[1] == nil)) {
			t.Fatalf("unexpected error pair: %v", errs)
		}
	})

	t.Run("peer_settles_claimed_entry_and_caller_cancels", func(t *testing.T) {
		ctx2, cancel2 := context.WithCancel(ctx)
		defer cancel2()
		blockJ2 := make(chan struct{})
		j2Claimed := make(chan struct{})
		var mu sync.Mutex
		dispatched := 0
		bothDispatched := make(chan struct{})
		claims := []*api.WorkerTask{tasks.byID["j2"], tasks.byID["j1"]}
		topo := &stubTopology{
			dispatch: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
				mu.Lock()
				dispatched++
				if dispatched == 2 {
					close(bothDispatched)
				}
				mu.Unlock()
				if unitID == "u1" {
					return &orchestration.TopologyUnit{ID: "u1", JobID: "j1"}, nil
				}
				return &orchestration.TopologyUnit{ID: "u2", JobID: "j2"}, nil
			},
			getUnit: func(_ context.Context, _, unitID string) (*orchestration.TopologyUnit, error) {
				return &orchestration.TopologyUnit{ID: unitID}, nil
			},
		}
		q := &stubQueue{
			claimNext: func(context.Context, worker.ClaimRequest) (*api.WorkerTask, error) {
				<-bothDispatched
				mu.Lock()
				defer mu.Unlock()
				next := claims[0]
				claims = claims[1:]
				return next, nil
			},
			complete: func(_ context.Context, task *api.WorkerTask, _ api.WorkerResult) (bool, error) {
				if task.ID == "j2" {
					close(j2Claimed)
					<-blockJ2
				}
				return true, nil
			},
		}

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		go func() {
			_, err := DispatchAndSettle(ctx, topo, q, tasks, "b1", "u1", api.WorkerResult{Status: "complete"})
			err1 <- err
		}()
		go func() {
			_, err := DispatchAndSettle(ctx2, topo, q, tasks, "b1", "u2", api.WorkerResult{Status: "complete"})
			err2 <- err
		}()
		<-j2Claimed
		cancel2()
		if err := <-err2; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller err = %v, want context.Canceled", err)
		}
		close(blockJ2)
		testutil.FailErr(t, "u1 settle", <-err1)
	})
}
