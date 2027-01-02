package descriptors

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestClassNamesMatchCapacityDiagnostics(t *testing.T) {
	cases := []struct {
		kind Class
		name string
	}{
		{Backing, "backing"},
		{Scan, "scan"},
		{Watch, "watch"},
		{Socket, "socket"},
		{Control, "control"},
		{Critical, "critical"},
		{Catalog, "catalog"},
		{Child, "child"},
		{Transient, "transient"},
		{Outbound, "outbound"},
		{Primary, "primary"},
		{classCount, "unknown"},
		{Class(255), "unknown"},
	}
	for _, tc := range cases {
		if got := tc.kind.String(); got != tc.name {
			t.Errorf("class %d string = %q, want %q", tc.kind, got, tc.name)
		}
	}
}

func TestReservationsAndNativeSlots(t *testing.T) {
	clock := time.Now()
	obs := Observation{limit: 128, Available: true, Count: 13, ids: map[uintptr]struct{}{}}
	c := newController(func() Observation { return obs }, func() time.Time { return clock })
	l, ok := c.TryAcquire(Scan, 50)
	if !ok {
		t.Fatal("warm ordinary budget unavailable")
	}
	for i := range 50 {
		fd := uintptr(100 + i)
		l.Attach(fd)
		obs.ids[fd] = struct{}{}
	}
	obs.Count += 50
	clock = clock.Add(sampleInterval)
	got := c.Snapshot()
	if got.Measured != 63 || got.Identified != 50 || got.Unmanaged != 13 {
		t.Fatalf("incorrect census: %+v", got)
	}
	if _, ok = c.TryAcquire(Scan, 2); ok {
		t.Fatal("ordinary acquisition invaded reserve")
	}
	control, ok := c.TryAcquire(Control, 1)
	if !ok {
		t.Fatal("no provision for control")
	}
	critical, ok := c.TryAcquire(Critical, CriticalSlots)
	if !ok {
		t.Fatal("no provision for settlement")
	}
	if _, ok = c.TryAcquire(Critical, 1); ok {
		t.Fatal("overspent protected envelope")
	}
	l.BeforeClose()
	l.Release()
	l.Release()
	control.Release()
	critical.Release()
	if c.Snapshot().Reserved != 0 {
		t.Fatal("release imbalance")
	}
}

func TestLimitRecovery(t *testing.T) {
	now := time.Now()
	ok := true
	confirmed := false
	c := newController(func() Observation { return Observation{limit: 256, Count: 20, Available: ok} }, func() time.Time { return now })
	c.confirm = func() bool { return confirmed }
	c.NoteError(fmt.Errorf("journal: %w", syscall.ENFILE))
	for range 3 {
		now = now.Add(sampleInterval)
		if c.Snapshot().Cause != SystemLimit {
			t.Fatal("low count cleared system shortage")
		}
	}
	confirmed = true
	now = now.Add(sampleInterval)
	if !c.Snapshot().Pressure {
		t.Fatal("early recovery on first real open")
	}
	now = now.Add(sampleInterval)
	if c.Snapshot().Pressure {
		t.Fatal("system pressure did not recover")
	}
	ok = false
	now = now.Add(sampleInterval)
	if _, ok := c.TryAcquire(Scan, 1); ok {
		t.Fatal("speculative grant with failed observation")
	}
	l, ok := c.TryAcquire(Critical, CriticalSlots)
	if !ok {
		t.Fatal("unavailable observer blocked bounded settlement")
	}
	l.Release()
	c.NoteError(syscall.EMFILE)
	if c.Snapshot().Cause != ProcessLimit {
		t.Fatal("wrong process pressure")
	}
}
func TestCanceledLeaseDoesNotConsumeCapacity(t *testing.T) {
	c := newController(func() Observation { return Observation{limit: 128, Count: 10, Available: true} }, time.Now)
	l, _ := c.TryAcquire(Backing, 8)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Acquire(ctx, Backing, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with canceled context returned %v, want context cancellation", err)
	}
	l.Release()
	if c.Snapshot().Reserved != 0 {
		t.Fatal("canceled waiter was granted")
	}
}
func TestStreamQuotaUsesPerson(t *testing.T) {
	var s Streams
	var releases []func()
	for group := range 8 {
		person := fmt.Sprintf("person-%d", group)
		for range 8 {
			release, ok := s.Subscribe(person)
			if !ok {
				t.Fatal("premature refusal")
			}
			releases = append(releases, release)
		}
		if _, ok := s.Subscribe(person); ok {
			t.Fatal("person exceeded quota")
		}
	}
	if _, ok := s.Subscribe("other"); ok {
		t.Fatal("global subscription overflow")
	}
	for _, release := range releases {
		release()
		release()
	}
	if s.total != 0 || len(s.users) != 0 {
		t.Fatal("subscription drain")
	}
}

func TestPolicyPressureDoesNotImplyNativeShortage(t *testing.T) {
	clock := time.Now()
	obs := Observation{Available: true, Count: 7000, limit: 8192, nativeSoft: 120000}
	c := newController(func() Observation { return obs }, func() time.Time { return clock })
	if s := c.Snapshot(); !s.Pressure || s.NearLimit {
		t.Fatalf("high ordinary pressure classified as service outage: %+v", s)
	}
	obs.limit = 128
	obs.nativeSoft = 128
	obs.Count = 116
	clock = clock.Add(sampleInterval)
	if !c.Snapshot().NearLimit {
		t.Fatal("missed near-native ceiling")
	}
	obs.Count = 16
	clock = clock.Add(sampleInterval)
	if !c.Snapshot().NearLimit {
		t.Fatal("single successful sample cleared the edge")
	}
	clock = clock.Add(sampleInterval)
	if c.Snapshot().NearLimit {
		t.Fatal("stable headroom did not restore service")
	}
}

func TestCatalogPressureDoesNotConsumeDescriptorService(t *testing.T) {
	now := time.Now()
	c := newController(func() Observation { return Observation{limit: 256, Count: 9, Available: true} }, func() time.Time { return now })
	c.ObserveCatalogBytes(60, 25, 40, 100)
	if s := c.Snapshot(); !s.Spill.Pressure || s.Pressure {
		t.Fatalf("mixed resource pressure: %+v", s)
	}
	c.ObserveCatalogBytes(10, 0, 1, 100)
	for i := range 2 {
		now = now.Add(sampleInterval)
		if got := c.Snapshot().Spill.Pressure; got != (i == 0) {
			t.Fatalf("sample %d pressure %v", i, got)
		}
	}
	c.NoteCatalogSpaceDenied()
	if !c.Snapshot().Spill.Pressure {
		t.Fatal("copy denial did not enter pressure")
	}
}

func TestOptionalWatchesYieldRoomForCatalog(t *testing.T) {
	observed := Observation{limit: 256, Count: 6, Available: true}
	c := newController(func() Observation { return observed }, time.Now)
	watch, ok := c.TryAcquire(Watch, 50)
	if !ok {
		t.Fatal("first native watcher refused")
	}
	observed.Count += 22
	if _, ok = c.TryAcquire(Watch, 50); ok {
		t.Fatal("second watch would crowd out live catalog fallback")
	}
	if got := c.Snapshot().Measured; got != 28 {
		t.Fatalf("watch admission used stale physical count %d", got)
	}
	catalog, ok := c.TryAcquire(Catalog, 16)
	if !ok {
		t.Fatal("polling fallback could not open catalog")
	}
	catalog.Release()
	watch.Release()
}

func TestUncontendedReleaseAndCanceledWaitEndWithTheirOwner(t *testing.T) {
	c := newController(func() Observation { return Observation{limit: 256, Count: 6, Available: true} }, time.Now)
	synctest.Test(t, func(t *testing.T) {
		l, ok := c.TryAcquire(Backing, 8)
		if !ok {
			t.Fatal("could not acquire backing capacity")
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := c.Acquire(ctx, Backing, 1); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire with canceled context returned %v, want context cancellation", err)
		}
		if c.changed != nil {
			t.Fatal("canceled waiter retained notification")
		}
		l.Release()
	})
	l, ok := c.TryAcquire(Backing, 1)
	if !ok {
		t.Fatal("subsequent native owner could not acquire")
	}
	l.Release()
}

func TestBlockedAdmissionWakesOnRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newController(func() Observation { return Observation{limit: 256, Count: 6, Available: true} }, time.Now)
		l, _ := c.TryAcquire(Backing, 8)
		done := make(chan *Lease, 1)
		go func() { next, _ := c.Acquire(t.Context(), Backing, 1); done <- next }()
		synctest.Wait()
		started := time.Now()
		l.Release()
		next := <-done
		if next == nil || !time.Now().Equal(started) {
			t.Fatal("waiter missed immediate release")
		}
		next.Release()
		if c.changed != nil || c.Snapshot().Reserved != 0 {
			t.Fatal("notification or lease survived its caller")
		}
	})
}

func TestOpaqueWatchHandoffAccountsForRetiringNativeHandles(t *testing.T) {
	now := time.Now()
	obs := Observation{limit: 256, Count: 6, Available: true}
	c := newController(func() Observation { return obs }, func() time.Time { return now })
	watch, ok := c.TryAcquire(Watch, 48)
	if !ok {
		t.Fatal("native watch unavailable")
	}
	obs.Count += 22
	watch.Release()
	next, ok := c.TryAcquire(Scan, 186)
	if ok {
		next.Release()
		t.Fatal("ordinary handoff spent the protected floor while native watcher handles were retiring")
	}
	next, ok = c.TryAcquire(Scan, 150)
	if !ok {
		t.Fatal("smaller ordinary acquisition should fit")
	}
	next.Release()
}

func TestWaitUntilReturnedWakesOnReleaseAndTimesOutWhenHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newController(func() Observation { return Observation{limit: 256, Count: 6, Available: true} }, time.Now)
		baseline := c.Snapshot()

		if _, err := c.WaitUntilReturned(t.Context(), baseline); err != nil {
			t.Fatalf("immediate WaitUntilReturned failed: %v", err)
		}

		lease, ok := c.TryAcquire(Outbound, 4)
		if !ok {
			t.Fatal("could not acquire outbound lease")
		}
		done := make(chan error, 1)
		go func() {
			_, err := c.WaitUntilReturned(t.Context(), baseline)
			done <- err
		}()
		synctest.Wait()
		started := time.Now()
		lease.Release()
		if err := <-done; err != nil {
			t.Fatalf("WaitUntilReturned after release failed: %v", err)
		}
		if !time.Now().Equal(started) {
			t.Fatal("WaitUntilReturned did not wake immediately on release")
		}

		held, ok := c.TryAcquire(Outbound, 4)
		if !ok {
			t.Fatal("could not acquire held outbound lease")
		}
		defer held.Release()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		snap, err := c.WaitUntilReturned(ctx, baseline)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("WaitUntilReturned on held lease err = %v, want DeadlineExceeded", err)
		}
		if snap.ByClass[Outbound] != baseline.ByClass[Outbound]+4 {
			t.Fatalf("snapshot outbound = %d, want %d", snap.ByClass[Outbound], baseline.ByClass[Outbound]+4)
		}
	})
}

func TestCriticalWaitersAreServedHoweverManyWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newController(func() Observation { return Observation{limit: 256, Count: 6, Available: true} }, time.Now)
		held, ok := c.TryAcquire(Critical, CriticalSlots)
		if !ok {
			t.Fatal("critical capacity unavailable")
		}
		const turns = maxWaiters + 1
		done := make(chan error, turns)
		for range turns {
			go func() {
				lease, err := c.Acquire(t.Context(), Critical, CriticalSlots)
				lease.Release()
				done <- err
			}()
		}
		synctest.Wait()
		held.Release()
		for range turns {
			if err := <-done; err != nil {
				t.Errorf("waiting critical caller: %v", err)
			}
		}
	})
}

func TestCriticalAdmissionRefusesAProcessLimitBelowItsReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newController(func() Observation { return Observation{limit: 48, Count: 6, Available: true} }, time.Now)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := c.Acquire(ctx, Critical, CriticalSlots); done <- err }()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, ErrCapacity) {
				t.Fatalf("acquire = %v, want %v", err, ErrCapacity)
			}
		default:
			t.Fatal("critical caller waits for capacity that no release can provide")
		}
	})
}
