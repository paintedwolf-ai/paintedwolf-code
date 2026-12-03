package hostpower

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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

func TestControllerInvalidatesPendingAvailability(t *testing.T) {
	for _, change := range []string{"idle", "disable", "shutdown"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, endProbe := context.WithCancel(t.Context())
				provider := &gatedInhibitor{ctx: ctx, started: make(chan struct{}, 1), lateOK: true}
				controller := NewWithInhibitor(true, provider)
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

func (p *slowAcquire) Acquire(ctx context.Context) (Lease, error) {
	close(p.started)
	<-ctx.Done()
	// A provider can finish granting a lease just as it receives cancellation.
	return p.fakeInhibitor.Acquire(ctx)
}

func TestControllerReleasesLeaseGrantedWhileWorkEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &slowAcquire{started: make(chan struct{})}
		controller := NewWithInhibitor(true, provider)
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

func (p *releaseFailureInhibitor) Acquire(ctx context.Context) (Lease, error) {
	held, err := p.fakeInhibitor.Acquire(ctx)
	return releaseFailureLease{held}, err
}

type releaseFailureLease struct{ Lease }

func (l releaseFailureLease) Release() error {
	return errors.Join(l.Lease.Release(), errors.New("release failed"))
}

func TestControllerReportsReleaseFailureWhenDisabled(t *testing.T) {
	controller := NewWithInhibitor(true, &releaseFailureInhibitor{})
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

func TestDisabledActivityEdgesDoNotProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, finish := context.WithCancel(t.Context())
		finish()
		p := &gatedInhibitor{ctx: ctx, lateOK: true}
		c := NewWithInhibitor(false, p)
		defer func() { _ = c.Close() }()
		c.SetActive("work", true)
		synctest.Wait()
		c.SetActive("work", false)
		synctest.Wait()
		if p.checks.Load() != 0 || p.acquireCount() != 0 {
			t.Fatalf("disabled events checked %d and acquired %d times", p.checks.Load(), p.acquireCount())
		}
	})
}

func TestIdleSnapshotsRefreshPlatformAvailability(t *testing.T) {
	p := &fakeInhibitor{unsupported: true}
	c := NewWithInhibitor(true, p)
	defer func() { _ = c.Close() }()
	if s := c.Snapshot(); s.Supported || s.Unavailable == "" {
		t.Fatalf("before service startup: %+v", s)
	}
	p.mu.Lock()
	p.unsupported = false
	p.mu.Unlock()
	if s := c.Snapshot(); !s.Supported || s.Unavailable != "" || s.Inhibiting {
		t.Fatalf("after service startup: %+v", s)
	}
}

func TestHealthyReplacementClearsReleaseError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &releaseFailureInhibitor{}
		c := NewWithInhibitor(true, p)
		defer func() { _ = c.Close() }()
		c.SetActive("turn", true)
		if !c.Snapshot().Inhibiting {
			t.Fatal("initial lease was not held")
		}
		p.leases[0].finish(nil)
		synctest.Wait()
		if s := c.Snapshot(); s.Inhibiting || s.LastError != "release failed" {
			t.Fatalf("after losing the lease: %+v", s)
		}
		<-time.After(retryDelay)
		synctest.Wait()
		if s := c.Snapshot(); !s.Inhibiting || s.LastError != "" || p.acquireCount() != 2 {
			t.Fatalf("after acquiring the replacement: %+v", s)
		}
		if err := c.Close(); err == nil || err.Error() != "release failed" {
			t.Fatalf("shutdown release error = %v", err)
		}
	})
}

func TestPendingSettingsProbeSurvivesLastActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, finish := context.WithCancel(t.Context())
		p := &gatedInhibitor{ctx: ctx, started: make(chan struct{}, 1), lateOK: true}
		c := NewWithInhibitor(false, p)
		defer func() { finish(); _ = c.Close() }()
		c.SetActive("turn", true)
		c.SetEnabled(true)
		<-p.started
		c.SetEnabled(false)
		c.SetEnabled(true)
		c.SetActive("turn", false)
		finish()
		synctest.Wait()
		if p.checks.Load() != 2 || p.acquireCount() != 0 {
			t.Fatalf("coalesced settings and idle edges checked %d and acquired %d times", p.checks.Load(), p.acquireCount())
		}
	})
}
