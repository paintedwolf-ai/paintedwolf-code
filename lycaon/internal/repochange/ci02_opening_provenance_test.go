package repochange

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A2: An initializing binding exposes its opening reservation before concurrent
// callers can proceed or take a cut, and captures the exact reserved epoch
// rather than a later CurrentEpoch sample.
func TestCI02OpeningReservationBlocksConcurrentBindersAndCapturesExactEpoch(t *testing.T) {
	root := t.TempDir()
	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)

	enteredHook := make(chan struct{})
	releaseHook := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseHook) })
	t.Cleanup(releaseOnce)
	var hookOnce sync.Once
	reg.beforeOpeningReserve = func() {
		hookOnce.Do(func() {
			close(enteredHook)
			<-releaseHook
		})
	}

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		reg.Ensure(t.Context(), root)
	}()
	testutil.AwaitClosed(t, "first Ensure paused before opening reservation", enteredHook)

	if cov := reg.Coverage(root); cov.Complete || cov.Opened.Value != 0 {
		t.Fatalf("coverage before reservation = %+v, want incomplete with zero Opened", cov)
	}
	if cov := reg.CredentialCoverage(root); cov.Complete || cov.Opened.Value != 0 {
		t.Fatalf("credential coverage before reservation = %+v, want incomplete with zero Opened", cov)
	}

	waiterReached := make(chan (<-chan struct{}), 8)
	waitHook := func(ready <-chan struct{}) {
		waiterReached <- ready
	}
	testOnWaitOpeningReservation.Store(&waitHook)
	t.Cleanup(func() { testOnWaitOpeningReservation.Store(nil) })

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		reg.Ensure(t.Context(), root)
	}()

	credDone := make(chan func(), 1)
	go func() {
		credDone <- reg.RegisterCredentialRoot(t.Context(), root)
	}()

	resyncDone := make(chan struct{})
	resyncEvent := make(chan Event, 4)
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == canonicalDir(root) && ev.ProducerCause == CauseCoverageResync {
			resyncEvent <- ev
		}
	}))
	go func() {
		defer close(resyncDone)
		reg.NotifyCoverageResync(t.Context(), root)
	}()

	// Confirm all three concurrent callers actually reached waitOpeningReservation
	// with the same live openingReady channel before releasing the reservation.
	var liveReady <-chan struct{}
	for idx := range 3 {
		select {
		case ready := <-waiterReached:
			if ready == nil {
				t.Fatalf("caller %d reached waitOpeningReservation with nil channel", idx+1)
			}
			if liveReady == nil {
				liveReady = ready
			} else if ready != liveReady {
				t.Fatalf("caller %d observed different openingReady channel", idx+1)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 3 concurrent callers reached waitOpeningReservation within hang guard", idx)
		}
	}
	select {
	case <-secondDone:
		t.Fatal("concurrent Ensure returned before opening reservation completed")
	case <-resyncDone:
		t.Fatal("concurrent NotifyCoverageResync returned before opening reservation completed")
	case <-credDone:
		t.Fatal("concurrent RegisterCredentialRoot returned before opening reservation completed")
	default:
	}

	releaseOnce()
	testutil.AwaitClosed(t, "first Ensure completed", firstDone)
	testutil.AwaitClosed(t, "second Ensure completed", secondDone)
	testutil.AwaitClosed(t, "NotifyCoverageResync completed", resyncDone)
	unreg := testutil.Receive(t, "concurrent RegisterCredentialRoot", credDone)
	t.Cleanup(unreg)

	// Advance the epoch after Ensure returns; Coverage.Opened must stay pinned
	// to the exact reserved epoch, not a later CurrentEpoch sample.
	later := Advance(root)
	cov := reg.Coverage(root)
	if cov.Incarnation == 0 || cov.Opened.Value == 0 || cov.Opened.Value >= later.Value {
		t.Fatalf("coverage after reservation = %+v (later=%+v), want exact reserved opening before later advance", cov, later)
	}

	ev := testutil.Receive(t, "coverage resync event", resyncEvent)
	opening, ok := ev.PureOpening()
	if !ok {
		t.Fatalf("coverage resync event %+v did not carry valid PureOpening", ev)
	}
	if opening.Incarnation != cov.Incarnation || opening.Epoch != cov.Opened {
		t.Fatalf("coverage resync opening = %+v, want incarnation=%d epoch=%+v", opening, cov.Incarnation, cov.Opened)
	}
}

// A2: Pure opening resyncs carry typed OpeningProvenance, while merging a real
// overflow/resync, pre-opening ordinary burst, debounce collapse, or epoch gap
// clears the opening-only proof. Post-opening ordinary events remain separate
// and contiguous.
func TestCI02DebounceSplitsPureOpeningFromRealLossAndAfterEvents(t *testing.T) {
	t.Run("pure opening and post-opening after-event", func(t *testing.T) {
		dir := t.TempDir()
		wantDir := canonicalDir(dir)
		var mu sync.Mutex
		var got []Event
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.ProjectDir == wantDir {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}
		}))

		d := newDebouncer(time.Hour)
		done, reserved := d.NotifyOpeningResync(t.Context(), dir, 42)
		if done == nil || reserved.Value == 0 || reserved.BootID == "" {
			t.Fatalf("NotifyOpeningResync = (%v, %+v), want valid reservation", done, reserved)
		}
		d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "sub/.env", Kind: WorktreeChangeContent}}, SourceWatcher)
		d.FlushForTest(t.Context())
		testutil.AwaitClosed(t, "debounced opening flushed", done)

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("delivered %d events, want opening resync + after event: %+v", len(got), got)
		}
		opening, ok := got[0].PureOpening()
		if !ok || opening.Incarnation != 42 || opening.Epoch != reserved {
			t.Fatalf("first event opening = (%+v, %v), want incarnation=42 epoch=%+v", opening, ok, reserved)
		}
		if _, ok := got[1].PureOpening(); ok {
			t.Fatalf("after-event must not carry pure opening proof: %+v", got[1])
		}
		if !got[1].ContiguousAfter(reserved) {
			t.Fatalf("after-event %+v not contiguous after opening %+v", got[1], reserved)
		}
	})

	t.Run("overflow merged with opening clears proof", func(t *testing.T) {
		dir := t.TempDir()
		wantDir := canonicalDir(dir)
		var mu sync.Mutex
		var got []Event
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.ProjectDir == wantDir {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}
		}))

		d := newDebouncer(time.Hour)
		done, _ := d.NotifyOpeningResync(t.Context(), dir, 7)
		d.NotifyWorktreeChangesWithCause(t.Context(), dir, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseWatcherOverflow)
		d.FlushForTest(t.Context())
		testutil.AwaitClosed(t, "overflow+opening flushed", done)

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("delivered %d events, want 1 collapsed resync: %+v", len(got), got)
		}
		if _, ok := got[0].PureOpening(); ok || got[0].OpenedEpoch != 0 {
			t.Fatalf("merged overflow+opening must clear proof: %+v", got[0])
		}
	})

	t.Run("opening merged into pre-existing burst clears proof", func(t *testing.T) {
		dir := t.TempDir()
		wantDir := canonicalDir(dir)
		var mu sync.Mutex
		var got []Event
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.ProjectDir == wantDir {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}
		}))

		d := newDebouncer(time.Hour)
		d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "pre.env", Kind: WorktreeChangeContent}}, SourceWatcher)
		done, reserved := d.NotifyOpeningResync(t.Context(), dir, 9)
		if reserved.Value == 0 {
			t.Fatal("expected non-zero reserved epoch when merging into existing burst")
		}
		d.FlushForTest(t.Context())
		testutil.AwaitClosed(t, "pre-burst+opening flushed", done)

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("delivered %d events, want 1 resync: %+v", len(got), got)
		}
		if _, ok := got[0].PureOpening(); ok || got[0].OpenedEpoch != 0 {
			t.Fatalf("opening merged into pre-existing burst must clear proof: %+v", got[0])
		}
	})

	t.Run("debounce collapse and bare OpenedEpoch fail PureOpening", func(t *testing.T) {
		dir := t.TempDir()
		wantDir := canonicalDir(dir)
		var mu sync.Mutex
		var got []Event
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.ProjectDir == wantDir {
				mu.Lock()
				got = append(got, ev)
				mu.Unlock()
			}
		}))

		d := newDebouncer(time.Hour)
		d.maxPaths = 1
		done, _ := d.NotifyOpeningResync(t.Context(), dir, 11)
		d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "a.txt", Kind: WorktreeChangeContent}}, SourceWatcher)
		d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "b.txt", Kind: WorktreeChangeContent}}, SourceWatcher)
		d.FlushForTest(t.Context())
		testutil.AwaitClosed(t, "collapsed burst flushed", done)

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 || !got[0].DebounceCollapsed {
			t.Fatalf("expected 1 collapsed event, got %+v", got)
		}
		if _, ok := got[0].PureOpening(); ok || got[0].OpenedEpoch != 0 {
			t.Fatalf("collapsed burst must not carry opening proof: %+v", got[0])
		}

		bare := Event{
			ProjectDir:    wantDir,
			Kind:          WorktreeChanged,
			Source:        SourceWatcher,
			ProducerCause: CauseOpeningBind,
			Changes:       []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}},
			WorktreeEpoch: 5,
			EpochBootID:   "boot-1",
			OpenedEpoch:   5,
		}
		if _, ok := bare.PureOpening(); ok {
			t.Fatalf("bare numeric OpenedEpoch without OpeningProvenance must not satisfy PureOpening")
		}
	})
}

// A2/A7: Startup waits cannot deadlock the observer that closes the initial
// publication, and SettleStatus succeeds while initial publication is pending.
func TestCI02StartupWaitCannotDeadlockInitialPublicationObserver(t *testing.T) {
	root := t.TempDir()
	reg := newWatcherRegistry()
	reg.debounce = newDebouncer(time.Hour)
	t.Cleanup(reg.CloseAll)

	wantDir := canonicalDir(root)
	observerEntered := make(chan struct{})
	releaseObserver := make(chan struct{})
	var once sync.Once
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == wantDir && ev.ProducerCause == CauseOpeningBind {
			once.Do(func() {
				// Observer queries coverage while holding initial publication open.
				_ = reg.Coverage(root)
				_ = reg.CredentialCoverage(root)
				close(observerEntered)
				<-releaseObserver
			})
		}
	}))

	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	t.Cleanup(unreg)

	cov := reg.CredentialCoverage(root)
	if !cov.Starting || cov.Ready == nil {
		t.Fatalf("expected Starting with non-nil Ready while initial publication is debounced, got %+v", cov)
	}

	// SettleStatus must not deadlock on w.syncCh while initial publication is pending.
	settled := make(chan SettleStatus, 1)
	go func() {
		settled <- reg.SettleStatus(t.Context(), root, 5*time.Second)
	}()

	testutil.AwaitClosed(t, "initial opening observer entered", observerEntered)
	close(releaseObserver)

	status := testutil.Receive(t, "SettleStatus during startup", settled)
	if status != SettleQuiet && status != SettleUnproven {
		t.Fatalf("SettleStatus = %v, want SettleQuiet or SettleUnproven", status)
	}
	testutil.AwaitClosed(t, "watcher startup Ready closed", cov.Ready)
	if after := reg.CredentialCoverage(root); !after.Complete {
		t.Fatalf("credential coverage after startup = %+v, want Complete", after)
	}
}

// A6/A7: Consumer unable to register fails closed (never Complete or
// StableIncomplete), and replacement/removal/shutdown release subscriptions.
func TestCI02UnregisteredRootFailsClosedAndLifecycleReleasesSubscriptions(t *testing.T) {
	root := t.TempDir()
	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)

	unreg := reg.RegisterCredentialRoot(t.Context(), root)
	testutil.WaitFor(t, "initial credential coverage complete", func() bool {
		return reg.CredentialCoverage(root).Complete
	})
	firstCov := reg.CredentialCoverage(root)

	// Simulate root watch missing from watched map (unable to register root).
	reg.mu.Lock()
	w := reg.byDir[canonicalDir(root)]
	reg.mu.Unlock()
	w.mu.Lock()
	savedCost := w.watched[w.root]
	delete(w.watched, w.root)
	w.mu.Unlock()

	missingCov := reg.CredentialCoverage(root)
	if missingCov.Complete || missingCov.StableIncomplete || !missingCov.RegistrationFailed {
		t.Fatalf("coverage with unregistered root = %+v, want Complete=false StableIncomplete=false RegistrationFailed=true", missingCov)
	}

	w.mu.Lock()
	w.watched[w.root] = savedCost
	w.mu.Unlock()

	// Replace watch at same path -> new incarnation.
	reg.CloseRoot(root)
	reg.Ensure(t.Context(), root)
	testutil.WaitFor(t, "replaced watcher complete", func() bool {
		return reg.CredentialCoverage(root).Complete
	})
	replacedCov := reg.CredentialCoverage(root)
	if replacedCov.Incarnation == firstCov.Incarnation {
		t.Fatalf("replaced watcher kept incarnation %d, want new incarnation", replacedCov.Incarnation)
	}

	// Unregister releases credential subscription cleanly.
	unreg()
	if after := reg.CredentialCoverage(root); after.Registered || after.Complete {
		t.Fatalf("after unregister coverage = %+v, want Registered=false Complete=false", after)
	}

	// Closed registry refuses new registrations and reports unavailable coverage.
	reg.CloseAll()
	subDir := filepath.Join(root, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(subDir, 0o755))
	noop := reg.RegisterCredentialRoot(t.Context(), subDir)
	noop()
	if closedCov := reg.CredentialCoverage(subDir); closedCov.Watching || closedCov.Complete || closedCov.StableIncomplete {
		t.Fatalf("closed registry coverage = %+v, want Watching=false Complete=false StableIncomplete=false", closedCov)
	}
}
