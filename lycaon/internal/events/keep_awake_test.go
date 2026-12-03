package events

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/hostpower"
	"github.com/lycaon/lycaon/pkg/api"
)

type activityInhibitor struct {
	probe    context.Context
	started  chan time.Time
	checks   atomic.Int32
	acquires atomic.Int32
	held     activityLease
}

func (p *activityInhibitor) Availability(ctx context.Context) error {
	p.checks.Add(1)
	if p.probe == nil {
		return nil
	}
	select {
	case p.started <- time.Now():
	default:
	}
	select {
	case <-p.probe.Done():
		return p.probe.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *activityInhibitor) Acquire(context.Context) (hostpower.Lease, error) {
	p.acquires.Add(1)
	return &p.held, nil
}

type activityLease struct{ releases atomic.Int32 }

func (*activityLease) Done() <-chan error { return nil }
func (*activityLease) Provider() string   { return "fixture" }
func (l *activityLease) Release() error {
	l.releases.Add(1)
	return nil
}

func TestActivityPublisherDoesNotWaitForUnavailableProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, finish := context.WithCancel(t.Context())
		platform := &activityInhibitor{probe: ctx, started: make(chan time.Time, 1)}
		c := hostpower.NewWithInhibitor(true, platform)
		defer func() {
			finish()
			_ = c.Close()
		}()
		p := &Publisher{Hub: NewMemoryHub(), ActivityObserver: c, TurnClockObserver: c}
		burst := make(chan struct{})
		published := make(chan struct{})
		go func() {
			for i := range 100 {
				if i == 1 {
					<-burst
				}
				p.PublishActivity(t.Context(), "project", "session", api.ActivityEvent{
					ActivityID: fmt.Sprintf("work-%d", i), Status: api.ActivityStatusActive,
				})
			}
			p.PublishTurnClock(t.Context(), api.TurnClock{SessionID: "session", Running: true})
			close(published)
		}()
		<-platform.started
		close(burst)
		synctest.Wait()
		select {
		case <-published:
		default:
			t.Fatal("activity publisher waited on the blocked platform")
		}
		if n := len(p.SessionActivities("session")); n != 100 || platform.checks.Load() != 1 {
			t.Fatalf("published %d distinct activity edges, checks = %d", n, platform.checks.Load())
		}
		finish()
		synctest.Wait()
		if platform.checks.Load() != 1 {
			t.Fatal("platform checked again before the retry")
		}
		start := time.Now()
		if delay := (<-platform.started).Sub(start); delay != 5*time.Second || platform.checks.Load() != 2 {
			t.Fatalf("second check after %v of virtual time, checks = %d", delay, platform.checks.Load())
		}
	})
}

func TestActivityPublisherHoldsOneLeaseUntilLastEdge(t *testing.T) {
	platform := &activityInhibitor{}
	c := hostpower.NewWithInhibitor(true, platform)
	defer func() { _ = c.Close() }()
	p := &Publisher{Hub: NewMemoryHub(), ActivityObserver: c, TurnClockObserver: c}
	p.PublishTurnClock(t.Context(), api.TurnClock{SessionID: "session", Running: true})
	if s := c.Snapshot(); !s.Inhibiting || s.Provider != "fixture" {
		t.Fatalf("clock started: %+v", s)
	}
	p.PublishActivity(t.Context(), "project", "session", api.ActivityEvent{ActivityID: "tool", Status: api.ActivityStatusActive})
	p.PublishTurnClock(t.Context(), api.TurnClock{SessionID: "session"})
	if s := c.Snapshot(); !s.Inhibiting || s.ActiveWorkCount != 1 || platform.held.releases.Load() != 0 {
		t.Fatalf("remaining tool activity: %+v", s)
	}
	if platform.checks.Load() != 1 || platform.acquires.Load() != 1 {
		t.Fatalf("held snapshots checked %d and acquired %d times", platform.checks.Load(), platform.acquires.Load())
	}
	p.PublishActivity(t.Context(), "project", "session", api.ActivityEvent{ActivityID: "tool", Status: api.ActivityStatusDone})
	if s := c.Snapshot(); s.Inhibiting || s.ActiveWorkCount != 0 || platform.held.releases.Load() != 1 {
		t.Fatalf("last activity ended: %+v", s)
	}
}
