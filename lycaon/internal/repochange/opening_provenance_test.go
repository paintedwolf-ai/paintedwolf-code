package repochange

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// An initializing binding holds concurrent binders and
// coverage resyncs until its opening reservation completes, and pins the
// exact reserved epoch rather than a later CurrentEpoch sample.
func TestOpeningReservationHoldsConcurrentCallersAndPinsReservedEpoch(t *testing.T) {
	root := t.TempDir()
	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)
	key := canonicalDir(root)

	// The opening reservation runs under the shared debouncer's lock; holding
	// it parks the first binding between publication and reservation.
	reg.debounce.mu.Lock()
	releaseOnce := sync.OnceFunc(reg.debounce.mu.Unlock)
	t.Cleanup(releaseOnce)

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		reg.Ensure(t.Context(), root)
	}()
	testutil.WaitFor(t, "first binding published before its reservation", func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return reg.byDir[key] != nil
	})

	if cov := reg.Coverage(root); cov.Complete || cov.Opened.Value != 0 {
		t.Fatalf("coverage before reservation = %+v, want incomplete with zero Opened", cov)
	}

	secondStarted := make(chan struct{})
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		close(secondStarted)
		reg.Ensure(t.Context(), root)
	}()

	resyncStarted := make(chan struct{})
	resyncDone := make(chan struct{})
	resyncEvent := make(chan Event, 4)
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == canonicalDir(root) && ev.ProducerCause == CauseCoverageResync {
			resyncEvent <- ev
		}
	}))
	go func() {
		defer close(resyncDone)
		close(resyncStarted)
		reg.NotifyCoverageResync(t.Context(), root)
	}()

	testutil.AwaitClosed(t, "concurrent Ensure started", secondStarted)
	testutil.AwaitClosed(t, "concurrent NotifyCoverageResync started", resyncStarted)
	holdTimer := time.NewTimer(50 * time.Millisecond)
	defer holdTimer.Stop()
	select {
	case <-secondDone:
		t.Fatal("concurrent Ensure returned before opening reservation completed")
	case <-resyncDone:
		t.Fatal("concurrent NotifyCoverageResync returned before opening reservation completed")
	case <-holdTimer.C:
	}

	releaseOnce()
	testutil.AwaitClosed(t, "first Ensure completed", firstDone)
	testutil.AwaitClosed(t, "second Ensure completed", secondDone)
	testutil.AwaitClosed(t, "NotifyCoverageResync completed", resyncDone)

	// The opening stays pinned across later publications.
	Notify(t.Context(), Event{ProjectDir: root, Kind: WorktreeChanged, Paths: []string{"later.txt"}})
	later := CurrentEpoch(root)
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

// Pure opening resyncs carry typed OpeningProvenance, while merging a real
// overflow/resync, pre-opening ordinary burst, debounce collapse, or epoch gap
// clears the opening-only proof. Post-opening ordinary events remain separate
// and contiguous.
func TestDebounceSplitsPureOpeningFromRealLossAndAfterEvents(t *testing.T) {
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
		if _, ok := got[0].PureOpening(); ok {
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
		if _, ok := got[0].PureOpening(); ok {
			t.Fatalf("opening merged into pre-existing burst must clear proof: %+v", got[0])
		}
	})

	t.Run("debounce collapse and missing provenance fail PureOpening", func(t *testing.T) {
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
		if _, ok := got[0].PureOpening(); ok {
			t.Fatalf("collapsed burst must not carry opening proof: %+v", got[0])
		}

		resync := Event{
			ProjectDir:    wantDir,
			Kind:          WorktreeChanged,
			Source:        SourceWatcher,
			ProducerCause: CauseOpeningBind,
			Changes:       []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}},
			WorktreeEpoch: 5,
			EpochBootID:   "boot-1",
		}
		if _, ok := resync.PureOpening(); ok {
			t.Fatal("an opening cause without typed provenance satisfied PureOpening")
		}
		// The producer cause is diagnostic; the provenance decides.
		resync.Opening = OpeningProvenance{Incarnation: 3, Epoch: Epoch{BootID: "boot-1", Value: 5}}
		resync.ProducerCause = CauseMixed
		if _, ok := resync.PureOpening(); !ok {
			t.Fatal("typed opening provenance was rejected for its diagnostic cause")
		}
	})
}

// An observer may ask for coverage while it holds the first publication, and a
// settle that starts meanwhile finishes.
func TestFirstPublicationObserverMayReadCoverage(t *testing.T) {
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
				_ = reg.Coverage(root)
				close(observerEntered)
				<-releaseObserver
			})
		}
	}))
	reg.Ensure(t.Context(), root)
	if cov := reg.Coverage(root); !cov.Watching || cov.Complete {
		t.Fatalf("coverage before the first publication = %+v, want an incomplete watch", cov)
	}
	settled := make(chan SettleStatus, 1)
	go func() { settled <- reg.SettleStatus(t.Context(), root, 5*time.Second) }()
	testutil.AwaitClosed(t, "first publication observer entered", observerEntered)
	close(releaseObserver)
	if status := testutil.Receive(t, "settle during startup", settled); status != SettleQuiet && status != SettleUnproven {
		t.Fatalf("SettleStatus = %v, want SettleQuiet or SettleUnproven", status)
	}
	testutil.WaitFor(t, "coverage complete after startup", func() bool { return reg.Coverage(root).Complete })
}

func TestReleaseRootStaysReleasedAgainstConcurrentEnsure(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	reg := newWatcherRegistry()
	t.Cleanup(reg.CloseAll)

	inCheck := make(chan struct{})
	allowCheck := make(chan struct{})
	var firstCall sync.Once
	attached := true
	var mu sync.Mutex
	t.Cleanup(reg.SetAttachments(func(context.Context, string) (bool, error) {
		blocked := false
		firstCall.Do(func() {
			blocked = true
			close(inCheck)
			<-allowCheck
		})
		if blocked {
			return true, nil
		}
		mu.Lock()
		defer mu.Unlock()
		return attached, nil
	}))

	ensureDone := make(chan error, 1)
	go func() {
		ensureDone <- reg.ensure(t.Context(), root, true)
	}()
	testutil.AwaitClosed(t, "concurrent ensure entered attachment check", inCheck)

	mu.Lock()
	attached = false
	mu.Unlock()
	reg.ReleaseRoot(root)
	close(allowCheck)
	testutil.FailErr(t, "concurrent ensure", testutil.Receive(t, "concurrent ensure finished", ensureDone))

	if reg.Coverage(root).Watching {
		t.Fatal("released root was opened by stale concurrent attached answer")
	}
	if !reg.attachments.isReleased(canonicalDir(root)) {
		t.Fatal("stale concurrent attached answer cleared released mark")
	}
	reg.Ensure(t.Context(), root)
	if reg.Coverage(root).Watching {
		t.Fatal("ordinary Ensure reopened a root that stayed detached after ReleaseRoot")
	}

	mu.Lock()
	attached = true
	mu.Unlock()
	reg.Ensure(t.Context(), root)
	if !reg.Coverage(root).Watching {
		t.Fatal("reattached root was not watchable again")
	}
}

func TestRefObserverArmRegistersExistingBranchFolders(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	gitDir := filepath.Join(root, ".git")
	featDir := filepath.Join(gitDir, "refs", "heads", "feat")
	nestedDir := filepath.Join(gitDir, "refs", "heads", "team", "sub")
	testutil.FailErr(t, "mkdir feat branch dir", os.MkdirAll(featDir, 0o755))
	testutil.FailErr(t, "mkdir nested branch dir", os.MkdirAll(nestedDir, 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/one\n"), 0o644))
	testutil.FailErr(t, "write feat/one", os.WriteFile(filepath.Join(featDir, "one"), []byte("1111111111111111111111111111111111111111\n"), 0o644))
	testutil.FailErr(t, "write team/sub/two", os.WriteFile(filepath.Join(nestedDir, "two"), []byte("2222222222222222222222222222222222222222\n"), 0o644))

	f := newRepositoryFixture(t)
	_ = f.checkout(root)
	f.mu.Lock()
	registered := make([]string, 0, len(f.added))
	for dir := range f.added {
		registered = append(registered, dir)
	}
	f.mu.Unlock()
	for _, want := range []string{
		filepath.Join(gitDir, "refs", "heads"),
		featDir,
		filepath.Join(gitDir, "refs", "heads", "team"),
		nestedDir,
	} {
		if !slices.Contains(registered, want) {
			t.Fatalf("arm did not register existing branch folder %q; registered=%v", want, registered)
		}
	}
}
