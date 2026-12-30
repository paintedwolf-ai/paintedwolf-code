package repoinfo

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// manualClock fires deferred work only when a test advances it.
type manualClock struct {
	mu      sync.Mutex
	now     time.Time
	pending []*manualTimer
}

type manualTimer struct {
	due     time.Time
	fire    func()
	stopped bool
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	timer := &manualTimer{due: c.now.Add(d), fire: f}
	c.pending = append(c.pending, timer)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		stopped := !timer.stopped
		timer.stopped = true
		return stopped
	}
}

func (c *manualClock) scheduled() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, timer := range c.pending {
		if !timer.stopped {
			n++
		}
	}
	return n
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for _, timer := range c.pending {
		if !timer.stopped && !timer.due.After(c.now) {
			timer.stopped = true
			due = append(due, timer.fire)
		}
	}
	c.mu.Unlock()
	for _, fire := range due {
		fire()
	}
}

// statusCatalog answers board peeks and admitting status checks from one
// status. Peeks can be made unavailable, as under contention, a fence, a
// retired store or an unsampled epoch.
type statusCatalog struct {
	repositoryIndex
	mu          sync.Mutex
	status      sourcecatalog.TreeStatus
	err         error
	unavailable bool
	checks      atomic.Int32
}

func (c *statusCatalog) set(status sourcecatalog.TreeStatus, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status, c.err = status, err
}

func (c *statusCatalog) current() (sourcecatalog.TreeStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, c.err
}

func (c *statusCatalog) PeekIndexStatus(context.Context, string, sourcecatalog.Root) (sourcecatalog.TreeStatus, bool) {
	status, _ := c.current()
	return status, !c.unavailable
}

func (c *statusCatalog) IndexStatus(context.Context, string, sourcecatalog.Root) (sourcecatalog.TreeStatus, error) {
	c.checks.Add(1)
	return c.current()
}

type followUpFixture struct {
	p        *fileProvider
	index    *statusCatalog
	clock    *manualClock
	dir      string
	measured atomic.Int32
	settled  atomic.Int32
}

func newFollowUpFixture(t *testing.T, index *statusCatalog) *followUpFixture {
	f := &followUpFixture{index: index, dir: t.TempDir(), clock: &manualClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}}
	f.p = newProviderWithAnalyze(func(context.Context, string) (*Brief, error) {
		f.measured.Add(1)
		status, _ := index.current()
		return &Brief{catalogInstance: status.Instance, Generation: status.Revision, FileCount: 2}, nil
	})
	t.Cleanup(func() { _ = f.p.Close() })
	f.p.clock = f.clock
	f.p.catalog = index
	f.p.resolveCatalogRoot = func(context.Context, string) (CatalogRoot, bool, error) {
		return CatalogRoot{ProjectID: "p", RootID: "r"}, true, nil
	}
	f.p.SetOnSettled(func(string) { f.settled.Add(1) })
	f.p.store(f.dir, &Brief{catalogInstance: 1, Generation: 7, FileCount: 2, Materialized: true, GeneratedAt: f.clock.Now(), measurementDuration: time.Hour})
	return f
}

// settle reads until the brief settles. Every unsettled read must leave
// background work whose end notifies, or exactly one paced follow-up.
func (f *followUpFixture) settle(t *testing.T) *Brief {
	t.Helper()
	for round := 1; round <= 4; round++ {
		before, epoch := f.settled.Load(), f.p.Epoch()
		b, err := f.p.Brief(t.Context(), f.dir)
		testutil.FailErr(t, "read the brief", err)
		if Settled(b) {
			return b
		}
		if !f.p.Busy() && f.p.Epoch() == epoch {
			t.Fatalf("round %d: an unsettled brief left no work: deferred=%d brief=%+v", round, f.clock.scheduled(), b)
		}
		testutil.FailErr(t, "join scheduled work", f.p.Wait(t.Context()))
		if f.settled.Load() == before && f.clock.scheduled() != 1 {
			t.Fatalf("round %d: work ended with neither a settle notification nor one paced follow-up (%d)", round, f.clock.scheduled())
		}
		if f.settled.Load() == before {
			return nil
		}
	}
	t.Fatal("the brief did not settle in four rounds")
	return nil
}

func TestUnavailableBoardStatusSchedulesWorkOrSettles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   sourcecatalog.TreeStatus
		err      error
		paced    bool
		partial  bool
		measured int32
	}{
		{name: "index confirms the measurement", status: sourcecatalog.TreeStatus{Instance: 1, Revision: 7, Complete: true}},
		{name: "index failed", status: sourcecatalog.TreeStatus{Instance: 1, Revision: 7, Error: "walk failed"}, partial: true},
		{name: "status check failed", err: errors.New("store expired"), partial: true},
		{name: "index replaced", status: sourcecatalog.TreeStatus{Instance: 2, Revision: 7, Complete: true}, measured: 1},
		{name: "index refreshing", status: sourcecatalog.TreeStatus{Instance: 1, Revision: 7, Refreshing: true}, paced: true, measured: 1},
		{name: "index moved on", status: sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Complete: true}, paced: true, measured: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := &statusCatalog{status: tc.status, err: tc.err, unavailable: true}
			f := newFollowUpFixture(t, index)
			brief := f.settle(t)
			if tc.paced {
				if brief != nil || f.measured.Load() != 0 || f.p.Busy() {
					t.Fatalf("paced revalidation ran early: brief=%+v measured=%d busy=%v", brief, f.measured.Load(), f.p.Busy())
				}
				index.set(sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Complete: true}, nil)
				f.clock.Advance(24 * time.Hour)
				brief = f.settle(t)
			}
			if brief == nil || brief.Partial != tc.partial || f.measured.Load() != tc.measured || f.p.Busy() || f.clock.scheduled() != 0 {
				t.Fatalf("brief=%+v measured=%d busy=%v deferred=%d", brief, f.measured.Load(), f.p.Busy(), f.clock.scheduled())
			}
		})
	}
}

// A board read of a refreshing index inside the measurement pace returns at
// once and schedules exactly one deferred follow-up, which Wait never joins.
func TestPacedRefreshingBriefDefersOneFollowUp(t *testing.T) {
	index := &statusCatalog{status: sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Refreshing: true}}
	f := newFollowUpFixture(t, index)
	for range 3 {
		b, err := f.p.Brief(t.Context(), f.dir)
		testutil.FailErr(t, "read the refreshing brief", err)
		if Settled(b) || !b.Refreshing {
			t.Fatalf("refreshing index produced %+v", b)
		}
	}
	testutil.FailErr(t, "wait must not join the pace", f.p.Wait(t.Context()))
	if f.clock.scheduled() != 1 || f.p.Busy() || f.measured.Load() != 0 || f.p.Epoch() != 0 {
		t.Fatalf("deferred=%d busy=%v measured=%d epoch=%d", f.clock.scheduled(), f.p.Busy(), f.measured.Load(), f.p.Epoch())
	}
	index.set(sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Complete: true}, nil)
	f.clock.Advance(24 * time.Hour)
	testutil.FailErr(t, "join the paced measurement", f.p.Wait(t.Context()))
	b, err := f.p.Brief(t.Context(), f.dir)
	testutil.FailErr(t, "read the settled brief", err)
	if !Current(b) || b.Generation != 8 || f.measured.Load() != 1 || f.settled.Load() != 1 || f.clock.scheduled() != 0 {
		t.Fatalf("brief=%+v measured=%d settled=%d deferred=%d", b, f.measured.Load(), f.settled.Load(), f.clock.scheduled())
	}
}

// Close stops deferred follow-ups, and a callback already running when the
// provider closed admits nothing.
func TestCloseStopsDeferredFollowUps(t *testing.T) {
	index := &statusCatalog{status: sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Refreshing: true}}
	f := newFollowUpFixture(t, index)
	_, err := f.p.Brief(t.Context(), f.dir)
	testutil.FailErr(t, "read the refreshing brief", err)
	if f.clock.scheduled() != 1 {
		t.Fatalf("deferred=%d, want one paced follow-up", f.clock.scheduled())
	}
	f.clock.mu.Lock()
	raced := f.clock.pending[0].fire
	f.clock.mu.Unlock()
	testutil.FailErr(t, "close the provider", f.p.Close())
	index.set(sourcecatalog.TreeStatus{Instance: 1, Revision: 8, Complete: true}, nil)
	f.clock.Advance(24 * time.Hour)
	raced()
	testutil.FailErr(t, "join after close", f.p.Wait(t.Context()))
	if f.clock.scheduled() != 0 || f.measured.Load() != 0 || f.p.Epoch() != 0 || f.p.Busy() || f.settled.Load() != 0 {
		t.Fatalf("deferred=%d measured=%d epoch=%d busy=%v settled=%d", f.clock.scheduled(), f.measured.Load(), f.p.Epoch(), f.p.Busy(), f.settled.Load())
	}
}
