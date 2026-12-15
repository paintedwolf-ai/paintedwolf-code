//go:build !darwin || !cgo

package repochange

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func subscribeForTest(t *testing.T, m *fsnotifyMux) *fsnotifyPlatformWatcher {
	t.Helper()
	w, err := m.subscribe()
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func TestWatchAdmissionRecoversAfterDescriptorCapacityReturns(t *testing.T) {
	controller := descriptors.Process()
	var leases []*descriptors.Lease
	release := func() {
		for _, lease := range leases {
			lease.Release()
		}
		leases = nil
	}
	defer release()
	for {
		lease, ok := controller.TryAcquire(descriptors.Watch, 4)
		if !ok {
			break
		}
		leases = append(leases, lease)
	}
	if len(leases) == 0 {
		t.Fatal("watch controller had no capacity to reserve")
	}
	reg := newBudgetedRegistry(16)
	t.Cleanup(reg.CloseAll)
	root := t.TempDir()
	reg.Ensure(t.Context(), root)
	if got := reg.Coverage(root); got.Complete || got.Watched != 0 {
		t.Fatalf("coverage during saturation = %+v, want no watch", got)
	}

	release()
	reg.Ensure(t.Context(), root)
	if got := reg.Coverage(root); got.Watched == 0 {
		t.Fatalf("coverage after releasing capacity = %+v, want root watch", got)
	}
}

// awaitEventNamed drains w until an event names want.
func awaitEventNamed(t *testing.T, w *fsnotifyPlatformWatcher, want string) {
	t.Helper()
	for {
		select {
		case ev := <-w.events:
			if ev.Name == want {
				return
			}
		case err := <-w.errors:
			t.Fatalf("stream error while waiting for %s: %v", want, err)
		case <-t.Context().Done():
			t.Fatalf("no event named %s", want)
		}
	}
}

// awaitNoEventNamed reports a delivery of unwanted within the queued events.
func awaitNoEventNamed(t *testing.T, w *fsnotifyPlatformWatcher, unwanted string) {
	t.Helper()
	for {
		select {
		case ev := <-w.events:
			if ev.Name == unwanted {
				t.Fatalf("unexpected event %s", unwanted)
			}
		default:
			return
		}
	}
}

func TestRootsShareOneStreamAndKeepTheirOwnRegistrations(t *testing.T) {
	m := &fsnotifyMux{}
	dir := t.TempDir()
	controller := descriptors.Process()
	watchLease := func() int { return controller.Snapshot().ByClass[descriptors.Watch] }
	baseline := watchLease()
	first := subscribeForTest(t, m)
	second := subscribeForTest(t, m)
	if got := watchLease(); got != baseline+4 {
		t.Fatalf("watch descriptors for two roots = %d, want %d", got, baseline+4)
	}
	stream := m.fw
	testutil.FailErr(t, "first add", first.Add(dir))
	testutil.FailErr(t, "second add", second.Add(dir))

	testutil.FailErr(t, "write one", os.WriteFile(filepath.Join(dir, "one"), nil, 0o644))
	awaitEventNamed(t, first, filepath.Join(dir, "one"))
	awaitEventNamed(t, second, filepath.Join(dir, "one"))

	// Releasing one root's registration keeps the directory watched for the other.
	testutil.FailErr(t, "first remove", first.Remove(dir))
	if !errors.Is(first.Remove(dir), fsnotify.ErrNonExistentWatch) {
		t.Fatal("removing an unregistered path succeeded")
	}
	if len(first.WatchList()) != 0 || !slices.Equal(second.WatchList(), []string{dir}) {
		t.Fatalf("watch lists = %v and %v", first.WatchList(), second.WatchList())
	}
	testutil.FailErr(t, "write two", os.WriteFile(filepath.Join(dir, "two"), nil, 0o644))
	awaitEventNamed(t, second, filepath.Join(dir, "two"))
	awaitNoEventNamed(t, first, filepath.Join(dir, "two"))

	testutil.FailErr(t, "first close", first.Close())
	testutil.FailErr(t, "first close again", first.Close())
	if !errors.Is(first.Add(dir), fsnotify.ErrClosed) {
		t.Fatal("closed root registered a directory")
	}
	if m.fw != stream {
		t.Fatal("closing one root replaced the shared stream")
	}
	if got := watchLease(); got != baseline+4 {
		t.Fatalf("watch descriptors after first close = %d, want %d", got, baseline+4)
	}
	testutil.FailErr(t, "write three", os.WriteFile(filepath.Join(dir, "three"), nil, 0o644))
	awaitEventNamed(t, second, filepath.Join(dir, "three"))

	testutil.FailErr(t, "second close", second.Close())
	if m.fw != nil {
		t.Fatal("the last root left the shared stream open")
	}
	again := subscribeForTest(t, m)
	if m.fw == nil || m.fw == stream {
		t.Fatal("a root after the last close did not open a fresh stream")
	}
	testutil.FailErr(t, "close fresh root", again.Close())
	if got := watchLease(); got != baseline {
		t.Fatalf("watch descriptors after all roots close = %d, want %d", got, baseline)
	}
}

// Closing a root returns its registrations to the stream, so a directory only
// it watched stops producing events for anyone.
func TestClosingARootReleasesOnlyItsDirectories(t *testing.T) {
	m := &fsnotifyMux{}
	shared, private := t.TempDir(), t.TempDir()
	keeper := subscribeForTest(t, m)
	leaver := subscribeForTest(t, m)
	testutil.FailErr(t, "keeper add", keeper.Add(shared))
	testutil.FailErr(t, "leaver add shared", leaver.Add(shared))
	testutil.FailErr(t, "leaver add private", leaver.Add(private))
	testutil.FailErr(t, "leaver close", leaver.Close())
	if got := m.fw.WatchList(); !slices.Equal(got, []string{streamPath(shared)}) {
		t.Fatalf("stream watches %v after close, want only the shared directory", got)
	}
	testutil.FailErr(t, "write shared", os.WriteFile(filepath.Join(shared, "kept"), nil, 0o644))
	awaitEventNamed(t, keeper, filepath.Join(shared, "kept"))
}

// inotify names events after the first path registered for an inode; each root
// still sees its own spelling.
func TestAliasedDirectoriesReportEachRootsSpelling(t *testing.T) {
	m := &fsnotifyMux{}
	physical := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	testutil.FailErr(t, "symlink", os.Symlink(physical, alias))
	direct := subscribeForTest(t, m)
	linked := subscribeForTest(t, m)
	testutil.FailErr(t, "direct add", direct.Add(physical))
	testutil.FailErr(t, "linked add", linked.Add(alias))

	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(physical, "f"), nil, 0o644))
	awaitEventNamed(t, direct, filepath.Join(physical, "f"))
	awaitEventNamed(t, linked, filepath.Join(alias, "f"))

	// Re-registering after the alias moves follows the new target only, and
	// releases the old one once no root listens there.
	testutil.FailErr(t, "direct close", direct.Close())
	moved := t.TempDir()
	testutil.FailErr(t, "unlink alias", os.Remove(alias))
	testutil.FailErr(t, "retarget alias", os.Symlink(moved, alias))
	testutil.FailErr(t, "linked re-add", linked.Add(alias))
	if slices.Contains(m.fw.WatchList(), streamPath(physical)) {
		t.Fatal("the stream still watches the alias's former target")
	}
	testutil.FailErr(t, "write old target", os.WriteFile(filepath.Join(physical, "g"), nil, 0o644))
	testutil.FailErr(t, "write new target", os.WriteFile(filepath.Join(moved, "h"), nil, 0o644))
	awaitEventNamed(t, linked, filepath.Join(alias, "h"))
	awaitNoEventNamed(t, linked, filepath.Join(alias, "g"))
}

// A root that stops draining loses events as an overflow; dispatch never waits
// on it, so other roots keep receiving.
func TestLaggingRootOverflowsWithoutBlockingOthers(t *testing.T) {
	m := &fsnotifyMux{}
	lagging := subscribeForTest(t, m)
	draining := subscribeForTest(t, m)
	m.mu.Lock()
	m.routes["/lag"] = map[*fsnotifyPlatformWatcher]string{lagging: "/lag"}
	m.routes["/drain"] = map[*fsnotifyPlatformWatcher]string{draining: "/drain"}
	m.mu.Unlock()
	for range rootEventBuffer + 1 {
		m.route(m.fw, backendEvent{event: fsnotify.Event{Name: "/lag/f", Op: fsnotify.Write}})
	}
	m.route(m.fw, backendEvent{event: fsnotify.Event{Name: "/drain/f", Op: fsnotify.Write}})
	if ev := <-draining.events; ev.Name != "/drain/f" {
		t.Fatalf("draining root received %+v", ev)
	}
	if err := <-lagging.errors; !errors.Is(err, fsnotify.ErrEventOverflow) {
		t.Fatalf("lagging root error = %v, want an overflow", err)
	}
	if len(draining.errors) != 0 {
		t.Fatal("the draining root was told about another root's overflow")
	}
}

func TestStreamErrorsReachEveryRoot(t *testing.T) {
	m := &fsnotifyMux{}
	roots := []*fsnotifyPlatformWatcher{subscribeForTest(t, m), subscribeForTest(t, m)}
	failure := errors.New("stream failed")
	for range rootErrorBuffer + 1 {
		m.broadcast(m.fw, failure)
	}
	for _, w := range roots {
		if len(w.errors) != rootErrorBuffer || !errors.Is(<-w.errors, failure) {
			t.Fatal("a root missed the stream error")
		}
	}
}

func TestStreamPathResolvesLinksAndKeepsMissingPaths(t *testing.T) {
	physical := t.TempDir()
	resolved, err := filepath.EvalSymlinks(physical)
	testutil.FailErr(t, "resolve", err)
	alias := filepath.Join(t.TempDir(), "alias")
	testutil.FailErr(t, "symlink", os.Symlink(physical, alias))
	if got := streamPath(alias); got != resolved {
		t.Fatalf("streamPath(alias) = %s, want %s", got, resolved)
	}
	missing := filepath.Join(physical, "gone", "..", "missing")
	if got := streamPath(missing); got != filepath.Join(physical, "missing") {
		t.Fatalf("streamPath(missing) = %s", got)
	}
}

// HasWatch must query the real backend in O(1) with zero WatchList allocations
// even when thousands of directories are registered, and immediately detect
// real backend loss without relying on logical streamPaths alone.
func TestHasWatchIsO1WithLargeRegisteredSet(t *testing.T) {
	m := &fsnotifyMux{}
	w := subscribeForTest(t, m)
	targetDir := t.TempDir()
	survivorDir := t.TempDir()
	testutil.FailErr(t, "add target", w.Add(targetDir))
	testutil.FailErr(t, "add survivor", w.Add(survivorDir))
	// Populate 2,000 synthetic entries in the backend and wrapper to exercise O(1).
	m.mu.Lock()
	for i := range 2000 {
		p := fmt.Sprintf("/synthetic/root/dir-%04d", i)
		w.streamPaths[p] = p
	}
	m.mu.Unlock()
	if !w.HasWatch(targetDir) || !w.HasWatch(survivorDir) {
		t.Fatal("HasWatch returned false for live registered paths")
	}
	if w.HasWatch("/synthetic/root/unregistered") {
		t.Fatal("HasWatch returned true for unregistered path")
	}
	allocs := testing.AllocsPerRun(50, func() {
		if !w.HasWatch(targetDir) {
			t.Fatal("HasWatch unexpectedly returned false")
		}
	})
	if allocs != 0 {
		t.Fatalf("HasWatch allocated %.1f times per call on a 2000-dir set, want 0 (O(1))", allocs)
	}
	// Drop targetDir directly from the underlying backend without updating
	// w.streamPaths: HasWatch must reflect the real backend loss while keeping
	// survivorDir live.
	testutil.FailErr(t, "drop target directly from backend", m.fw.Remove(streamPath(targetDir)))
	if w.HasWatch(targetDir) {
		t.Fatal("HasWatch reported live after real backend watch removal")
	}
	if !w.HasWatch(survivorDir) {
		t.Fatal("HasWatch lost surviving root when peer backend watch was dropped")
	}
}

func TestDelayedWatchLossDoesNotHarmFreshRebind(t *testing.T) {
	m := &fsnotifyMux{}
	w := subscribeForTest(t, m)
	dir := t.TempDir()
	testutil.FailErr(t, "initial add", w.Add(dir))
	stream := streamPath(dir)

	m.mu.Lock()
	oldReg := m.routeReg[stream]
	m.mu.Unlock()
	if oldReg == 0 {
		t.Fatal("initial registration ID was 0")
	}

	// Simulate backend drop + fresh rebind yielding a new registration ID.
	testutil.FailErr(t, "drop backend watch", m.fw.Remove(stream))
	testutil.FailErr(t, "rebind add", w.Add(dir))
	m.mu.Lock()
	newReg := m.routeReg[stream]
	m.mu.Unlock()
	if newReg == oldReg {
		t.Fatalf("rebind reused old registration ID %d", oldReg)
	}

	// Delayed loss for oldReg must be ignored and leave the fresh rebind live.
	m.handleLost(m.fw, watchLoss{path: stream, regID: oldReg})
	if !w.HasWatch(dir) {
		t.Fatal("delayed old watchLoss tore down fresh rebind")
	}
	testutil.FailErr(t, "write after delayed loss", os.WriteFile(filepath.Join(dir, "live.txt"), []byte("ok"), 0o644))
	awaitEventNamed(t, w, filepath.Join(dir, "live.txt"))
}

func TestStreamFailureDoesNotAcknowledgeAPendingSentinel(t *testing.T) {
	pending := make(chan SettleStatus, 1)
	mux := &fsnotifyMux{sentinels: map[string]chan SettleStatus{"pending": pending}}
	mux.broadcast(nil, fsnotify.ErrEventOverflow)
	select {
	case status := <-pending:
		if status != SettleUnproven {
			t.Fatalf("interrupted sentinel reported %v", status)
		}
	default:
		t.Fatal("stream failure did not cancel pending sentinel")
	}
}

func TestStaleBackendEventDoesNotReachFreshRebindOrSupersededStream(t *testing.T) {
	t.Run("same_stream_changed_registration", func(t *testing.T) {
		m := &fsnotifyMux{}
		w1 := subscribeForTest(t, m)
		w2 := subscribeForTest(t, m)
		dir := t.TempDir()
		testutil.FailErr(t, "w1 add", w1.Add(dir))
		stream := streamPath(dir)

		m.mu.Lock()
		oldReg := m.routeReg[stream]
		activeFW := m.fw
		m.mu.Unlock()
		if oldReg == 0 {
			t.Fatal("initial registration ID was 0")
		}

		// Drop old backend watch and rebind under a new registration ID while a
		// second subscriber shares the same mux stream.
		testutil.FailErr(t, "drop backend watch", activeFW.Remove(stream))
		testutil.FailErr(t, "w1 close", w1.Close())
		testutil.FailErr(t, "w2 add", w2.Add(dir))

		m.mu.Lock()
		newReg := m.routeReg[stream]
		m.mu.Unlock()
		if newReg == oldReg {
			t.Fatalf("rebind reused old registration ID %d", oldReg)
		}

		// A delayed Rename(dir) from oldReg must be ignored, while a matching
		// child write from newReg reaches w2.
		m.route(activeFW, backendEvent{
			event: fsnotify.Event{Name: stream, Op: fsnotify.Rename},
			regID: oldReg,
		})
		m.route(activeFW, backendEvent{
			event: fsnotify.Event{Name: filepath.Join(stream, "fresh.txt"), Op: fsnotify.Write},
			regID: newReg,
		})
		select {
		case ev := <-w2.events:
			want := filepath.Join(dir, "fresh.txt")
			if ev.Name != want || ev.Op != fsnotify.Write {
				t.Fatalf("w2 received %+v, want Write %q (stale Rename leaked?)", ev, want)
			}
		default:
			t.Fatal("w2 did not receive event for active registration")
		}
	})

	t.Run("retired_backend_stream", func(t *testing.T) {
		m := &fsnotifyMux{}
		w1 := subscribeForTest(t, m)
		dir := t.TempDir()
		testutil.FailErr(t, "w1 add", w1.Add(dir))
		stream := streamPath(dir)

		m.mu.Lock()
		retiredFW := m.fw
		retiredReg := m.routeReg[stream]
		m.mu.Unlock()

		// Closing the last subscriber retires retiredFW; subscribing w2 opens a new backendStream.
		testutil.FailErr(t, "w1 close", w1.Close())
		w2 := subscribeForTest(t, m)
		testutil.FailErr(t, "w2 add", w2.Add(dir))

		m.mu.Lock()
		currentFW := m.fw
		currentReg := m.routeReg[stream]
		m.mu.Unlock()
		if currentFW == retiredFW {
			t.Fatal("expected a fresh backendStream after closing last subscriber")
		}

		// Even if the retired stream reused the same registration ID (1), events
		// and errors from retiredFW must be ignored.
		m.route(retiredFW, backendEvent{
			event: fsnotify.Event{Name: stream, Op: fsnotify.Rename},
			regID: retiredReg,
		})
		m.broadcast(retiredFW, fsnotify.ErrEventOverflow)
		m.handleLost(retiredFW, watchLoss{path: stream, regID: retiredReg})
		if len(w2.errors) != 0 {
			t.Fatalf("retired stream delivered errors to fresh subscriber: %d", len(w2.errors))
		}

		// Matching event on currentFW still reaches w2.
		m.route(currentFW, backendEvent{
			event: fsnotify.Event{Name: filepath.Join(stream, "live.txt"), Op: fsnotify.Write},
			regID: currentReg,
		})
		select {
		case ev := <-w2.events:
			want := filepath.Join(dir, "live.txt")
			if ev.Name != want || ev.Op != fsnotify.Write {
				t.Fatalf("w2 received %+v, want Write %q", ev, want)
			}
		default:
			t.Fatal("w2 did not receive event from active backendStream")
		}
	})
}

func awaitRemoveNamed(t *testing.T, w *fsnotifyPlatformWatcher, want string) {
	t.Helper()
	testutil.WaitFor(t, "remove event on "+want, func() bool {
		for {
			select {
			case ev := <-w.events:
				if ev.Name == want && ev.Op&fsnotify.Remove != 0 {
					return true
				}
			default:
				return false
			}
		}
	})
}

func TestNestedParentAndChildWatchersBothReceiveChildRemoval(t *testing.T) {
	m := &fsnotifyMux{}
	parent := t.TempDir()
	child := filepath.Join(parent, "nested")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(child, 0o755))

	parentOnly := subscribeForTest(t, m)
	childOnly := subscribeForTest(t, m)
	both := subscribeForTest(t, m)

	testutil.FailErr(t, "parentOnly add", parentOnly.Add(parent))
	testutil.FailErr(t, "childOnly add", childOnly.Add(child))
	testutil.FailErr(t, "both add parent", both.Add(parent))
	testutil.FailErr(t, "both add child", both.Add(child))

	testutil.FailErr(t, "remove child", os.Remove(child))

	awaitRemoveNamed(t, parentOnly, child)
	awaitRemoveNamed(t, childOnly, child)
	awaitRemoveNamed(t, both, child)
}
