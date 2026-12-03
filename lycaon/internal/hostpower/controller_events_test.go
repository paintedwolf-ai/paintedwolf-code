package hostpower

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// gatedInhibitor models a platform probe with a deadline the test controls.
// A late successful reply exercises invalidation independently of its outcome.
type gatedInhibitor struct {
	fakeInhibitor
	ctx     context.Context
	checks  atomic.Int32
	started chan struct{}
	lateOK  bool
}

func (p *gatedInhibitor) Availability(context.Context) error {
	p.checks.Add(1)
	select {
	case p.started <- struct{}{}:
	default:
	}
	<-p.ctx.Done()
	if p.lateOK {
		return nil
	}
	return p.ctx.Err()
}

func TestActivityPublisherDoesNotWaitForUnavailableProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, endProbe := context.WithCancel(t.Context())
		provider := &gatedInhibitor{ctx: ctx, started: make(chan struct{}, 1)}
		controller := newController(true, provider)
		defer func() {
			endProbe()
			_ = controller.Close()
		}()
		probeStarted := make(chan struct{})
		published := make(chan struct{})
		go func() {
			for i := range 100 {
				if i == 1 {
					<-probeStarted
				}
				controller.ObserveActivity(api.ActivityEvent{
					ActivityID: fmt.Sprintf("work-%d", i%2), Status: api.ActivityStatusActive,
				})
			}
			close(published)
		}()
		<-provider.started
		close(probeStarted)
		synctest.Wait()
		select {
		case <-published:
		default:
			t.Fatal("an activity publisher waited for the provider")
		}
		if checks := provider.checks.Load(); checks != 1 {
			t.Fatalf("checks with first probe pending = %d, want 1", checks)
		}
		endProbe()
		synctest.Wait()
		controller.ObserveTurnClock(api.TurnClock{SessionID: "root", Running: true})
		status := controller.Snapshot()
		if status.Supported || status.ActiveWorkCount != 3 || provider.checks.Load() != 1 {
			t.Fatalf("cached unavailable status = %+v, checks = %d", status, provider.checks.Load())
		}
		start := time.Now()
		<-provider.started
		synctest.Wait()
		if delay := time.Since(start); delay != retryDelay || provider.checks.Load() != 2 {
			t.Fatalf("second probe after %v of virtual time, checks = %d", delay, provider.checks.Load())
		}
	})
}

func TestControllerInvalidatesPendingAvailability(t *testing.T) {
	for _, change := range []string{"idle", "disable", "shutdown"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, endProbe := context.WithCancel(t.Context())
				provider := &gatedInhibitor{ctx: ctx, started: make(chan struct{}, 1), lateOK: true}
				controller := newController(true, provider)
				defer func() {
					endProbe()
					_ = controller.Close()
				}()
				controller.SetActive("turn", true)
				<-provider.started
				switch change {
				case "idle":
					controller.SetActive("turn", false)
				case "disable":
					controller.SetEnabled(false)
				case "shutdown":
					go func() { _ = controller.Close() }()
				}
				synctest.Wait()
				endProbe()
				synctest.Wait()
				if status := controller.Snapshot(); status.Inhibiting || provider.acquireCount() != 0 {
					t.Fatalf("lease acquired after %s: %+v, acquisitions %d", change, status, provider.acquireCount())
				}
			})
		})
	}
}

type slowAcquire struct {
	fakeInhibitor
	started chan struct{}
}

func (p *slowAcquire) Acquire(ctx context.Context) (lease, error) {
	close(p.started)
	<-ctx.Done()
	// A provider can finish granting a lease just as it receives cancellation.
	return p.fakeInhibitor.Acquire(ctx)
}

func TestControllerReleasesLeaseGrantedWhileWorkEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &slowAcquire{started: make(chan struct{})}
		controller := newController(true, provider)
		defer func() { _ = controller.Close() }()
		controller.SetActive("turn", true)
		<-provider.started
		controller.SetActive("turn", false)
		synctest.Wait()
		if status := controller.Snapshot(); status.Inhibiting || status.ActiveWorkCount != 0 {
			t.Fatalf("idle controller published a stale grant: %+v", status)
		}
		if provider.acquireCount() != 1 || !provider.leases[0].released {
			t.Fatal("idle controller left the stale grant held")
		}
	})
}

type releaseFailureInhibitor struct {
	fakeInhibitor
}

func (p *releaseFailureInhibitor) Acquire(ctx context.Context) (lease, error) {
	held, err := p.fakeInhibitor.Acquire(ctx)
	return releaseFailureLease{held}, err
}

type releaseFailureLease struct{ lease }

func (l releaseFailureLease) Release() error {
	return errors.Join(l.lease.Release(), errors.New("release failed"))
}

func TestControllerReportsReleaseFailureWhenDisabled(t *testing.T) {
	controller := newController(true, &releaseFailureInhibitor{})
	defer func() { _ = controller.Close() }()
	controller.SetActive("turn", true)
	if !controller.Snapshot().Inhibiting {
		t.Fatal("expected a held assertion before turning keep-awake off")
	}
	controller.SetEnabled(false)
	if got := controller.Snapshot(); got.Inhibiting || got.LastError != "release failed" {
		t.Fatalf("status after failed release = %+v", got)
	}
}
