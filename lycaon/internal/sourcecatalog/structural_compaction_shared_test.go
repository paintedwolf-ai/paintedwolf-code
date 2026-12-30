package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedDummySegments(t *testing.T, dir string, dst map[uint32]*structuralSegment, count int) {
	t.Helper()
	for len(dst) < count {
		seg, err := newStructuralSegments(dir, structuralMemoryLimit)
		testutil.FailErr(t, "create structural segment", err)
		id := structuralSegmentSerial.Add(1)
		entry := &structuralSegment{bytes: seg}
		entry.refs.Store(1)
		dst[id] = entry
	}
}

// holdAllButOneCatalogConnection reserves every Catalog descriptor slot except
// a single connection so any second concurrent compaction temporary database is
// immediately refused with descriptors.ErrCapacity.
func holdAllButOneCatalogConnection(t *testing.T) {
	t.Helper()
	var held []*descriptors.Lease
	t.Cleanup(func() {
		for _, lease := range held {
			lease.Release()
		}
	})
	for {
		lease, ok := descriptors.Process().TryAcquire(descriptors.Catalog, descriptors.PrimaryConnectionSlots)
		if !ok {
			break
		}
		held = append(held, lease)
	}
	if len(held) == 0 {
		t.Fatal("no Catalog descriptor slots available to leave a single connection")
	}
	held[len(held)-1].Release()
	held = held[:len(held)-1]
}

func TestConcurrentDirectoryReadsShareSingleCompactionAcrossSegmentBound(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootPath := t.TempDir()
	const parallelDirs = 160
	for i := range parallelDirs {
		dir := filepath.Join(rootPath, fmt.Sprintf("par-%03d", i))
		testutil.FailErr(t, "create directory", os.Mkdir(dir, 0o700))
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("ok"), 0o600))
	}

	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	root := Root{ID: "root", Path: rootPath}
	_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "observe root", err)

	store, err := catalog.Trees.indexStore(t.Context(), "project", root)
	testutil.FailErr(t, "resolve index store", err)
	store.mu.Lock()
	seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, maxPublishedSegments)
	store.mu.Unlock()

	holdAllButOneCatalogConnection(t)

	start := make(chan struct{})
	errs := make(chan error, parallelDirs+1)
	var wg sync.WaitGroup
	for i := range parallelDirs {
		dir := fmt.Sprintf("par-%03d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, obsErr := catalog.Directories.ObserveDirectory(t.Context(), "project", root, dir, DirectoryRead{Priority: backgroundwork.PriorityInteractive})
			if obsErr != nil {
				errs <- fmt.Errorf("%s: %w", dir, obsErr)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if _, cpErr := store.checkpointStructure(t.Context()); cpErr != nil {
			errs <- fmt.Errorf("checkpoint: %w", cpErr)
		}
	}()
	close(start)
	wg.Wait()
	close(errs)

	for runErr := range errs {
		t.Errorf("concurrent read failed: %v", runErr)
	}
	if store.compaction.lastCompactedGen() == 0 {
		t.Fatal("expected at least one shared compaction across segment bound")
	}

	nav, err := catalog.Directories.OpenNavigation(t.Context(), "project", root)
	testutil.FailErr(t, "open navigation", err)
	defer func() { _ = nav.Close() }()
	for i := range parallelDirs {
		dir := fmt.Sprintf("par-%03d", i)
		state, stateErr := nav.State(t.Context(), dir)
		testutil.FailErr(t, "read directory state "+dir, stateErr)
		if !state.Complete || state.Failure != "" {
			t.Fatalf("%s state = %+v, want complete without failure", dir, state)
		}
		entry, entryErr := nav.Entry(t.Context(), dir+"/marker.txt")
		testutil.FailErr(t, "read marker entry "+dir, entryErr)
		if entry.Path != dir+"/marker.txt" {
			t.Fatalf("marker entry = %+v", entry)
		}
	}
}

func TestSharedCompactionWaiterAndStarterCancelDoNotAbortOtherWaiters(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootPath := t.TempDir()
	for i := range 3 {
		dir := filepath.Join(rootPath, fmt.Sprintf("dir-%d", i))
		testutil.FailErr(t, "create directory", os.Mkdir(dir, 0o700))
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(dir, "marker.txt"), []byte("ok"), 0o600))
	}

	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	root := Root{ID: "root", Path: rootPath}
	_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "observe root", err)

	store, err := catalog.Trees.indexStore(t.Context(), "project", root)
	testutil.FailErr(t, "resolve index store", err)
	store.mu.Lock()
	seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, maxPublishedSegments)
	store.mu.Unlock()

	holdAllButOneCatalogConnection(t)

	// Hold the publication freeze so the shared compaction starts and blocks
	// before opening its temporary database.
	thaw, err := store.freezeStructurePublication(t.Context())
	testutil.FailErr(t, "freeze publication", err)
	thawed := false
	defer func() {
		if !thawed {
			thaw()
		}
	}()

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() {
		_, obsErr := catalog.Directories.ObserveDirectory(ctx1, "project", root, "dir-0", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		done1 <- obsErr
	}()
	testutil.WaitFor(t, "shared compaction flight starts", func() bool {
		store.compaction.mu.Lock()
		active := store.compaction.active != nil
		store.compaction.mu.Unlock()
		return active
	})

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		_, obsErr := catalog.Directories.ObserveDirectory(ctx2, "project", root, "dir-1", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		done2 <- obsErr
	}()

	done3 := make(chan error, 1)
	go func() {
		_, obsErr := catalog.Directories.ObserveDirectory(t.Context(), "project", root, "dir-2", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		done3 <- obsErr
	}()

	// Cancel a joining waiter and the starting caller while compaction is blocked.
	cancel2()
	if err := <-done2; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter err = %v, want context.Canceled", err)
	}
	cancel1()
	if err := <-done1; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled starter err = %v, want context.Canceled", err)
	}

	// Release the freeze: the shared compaction completes and the remaining
	// waiter lands its directory listing in the head.
	thawed = true
	thaw()
	if err := <-done3; err != nil {
		t.Fatalf("remaining waiter err = %v, want nil", err)
	}

	nav, err := catalog.Directories.OpenNavigation(t.Context(), "project", root)
	testutil.FailErr(t, "open navigation", err)
	defer func() { _ = nav.Close() }()
	entry, err := nav.Entry(t.Context(), "dir-2/marker.txt")
	testutil.FailErr(t, "read remaining waiter entry", err)
	if entry.Path != "dir-2/marker.txt" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestOversizedBuilderTerminatesInsteadOfLooping(t *testing.T) {
	for _, tc := range []struct {
		name              string
		headSegments      int
		markHeadCompacted bool
	}{
		{"head_below_48_segments", 10, false},
		{"compacted_head_with_multiple_segments", 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
			rootPath := t.TempDir()
			testutil.FailErr(t, "create sub", os.Mkdir(filepath.Join(rootPath, "sub"), 0o700))

			catalog := New()
			t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
			root := Root{ID: "root", Path: rootPath}
			_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
			testutil.FailErr(t, "observe root", err)

			store, err := catalog.Trees.indexStore(t.Context(), "project", root)
			testutil.FailErr(t, "resolve index store", err)
			store.mu.Lock()
			seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, tc.headSegments)
			expected := store.structure.id
			base := store.structure
			store.mu.Unlock()
			if tc.markHeadCompacted {
				store.compaction.mu.Lock()
				store.compaction.lastCompacted = expected
				store.compaction.mu.Unlock()
			}

			builder, err := newStructuralBuilder(store, base)
			testutil.FailErr(t, "create structural builder", err)
			defer builder.close()
			testutil.FailErr(t, "observe sub", builder.observe(t.Context(), directoryDiscovery{
				observation: DirectoryObservation{Path: "sub", Complete: true},
			}))
			builder.writer.mu.Lock()
			seedDummySegments(t, filepath.Dir(store.structureFile), builder.writer.segments, maxPublishedSegments)
			builder.writer.mu.Unlock()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err = store.publishStructure(ctx, builder, expected)
			if err != nil && !errors.Is(err, pagedview.ErrBudget) {
				t.Fatalf("publishStructure did not terminate cleanly: %v", err)
			}
			if tc.markHeadCompacted && store.compaction.lastCompactedGen() != expected {
				t.Fatalf("compacted head triggered redundant head compaction: lastCompacted=%d want %d", store.compaction.lastCompactedGen(), expected)
			}
		})
	}
}

func TestSharedCompactionCandidateIsolationAndSharedFailure(t *testing.T) {
	t.Run("candidate_cancel_does_not_fail_waiter_publication", func(t *testing.T) {
		t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
		rootPath := t.TempDir()
		testutil.FailErr(t, "create dir-b", os.Mkdir(filepath.Join(rootPath, "dir-b"), 0o700))
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(rootPath, "dir-b", "marker.txt"), []byte("ok"), 0o600))

		catalog := New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
		root := Root{ID: "root", Path: rootPath}
		_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		testutil.FailErr(t, "observe root", err)

		store, err := catalog.Trees.indexStore(t.Context(), "project", root)
		testutil.FailErr(t, "resolve index store", err)
		store.mu.Lock()
		seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, maxPublishedSegments)
		store.mu.Unlock()

		pin, err := store.retainGeneration(headGeneration, true)
		testutil.FailErr(t, "retain head", err)
		defer pin.Release()

		// Hold store.mu so caller A registers its candidate flight and pauses
		// before newStructuralCompaction while caller B enters compactHead.
		store.mu.Lock()
		candCtx, candCancel := context.WithCancel(t.Context())
		defer candCancel()
		candDone := make(chan error, 1)
		go func() {
			packed, cerr := store.compaction.compactCandidate(candCtx, store, pin.value)
			if packed != nil {
				packed.close()
			}
			candDone <- cerr
		}()

		testutil.WaitFor(t, "compactCandidate registers active flight", func() bool {
			store.compaction.mu.Lock()
			active := store.compaction.active != nil
			store.compaction.mu.Unlock()
			return active
		})

		pubDone := make(chan error, 1)
		go func() {
			_, perr := catalog.Directories.ObserveDirectory(t.Context(), "project", root, "dir-b", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
			pubDone <- perr
		}()

		// Cancel caller A's private candidate flight and release store.mu.
		candCancel()
		store.mu.Unlock()

		if cerr := <-candDone; !errors.Is(cerr, context.Canceled) {
			t.Fatalf("compactCandidate err = %v, want context.Canceled", cerr)
		}
		if perr := <-pubDone; perr != nil {
			t.Fatalf("waiter B publication err = %v, want nil after caller A canceled candidate", perr)
		}

		nav, err := catalog.Directories.OpenNavigation(t.Context(), "project", root)
		testutil.FailErr(t, "open navigation", err)
		defer func() { _ = nav.Close() }()
		entry, err := nav.Entry(t.Context(), "dir-b/marker.txt")
		testutil.FailErr(t, "read dir-b marker", err)
		if entry.Path != "dir-b/marker.txt" {
			t.Fatalf("entry = %+v", entry)
		}
	})

	t.Run("candidate_over_limit_does_not_fail_waiter_publication", func(t *testing.T) {
		t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
		rootPath := t.TempDir()
		testutil.FailErr(t, "create dir-b", os.Mkdir(filepath.Join(rootPath, "dir-b"), 0o700))
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(rootPath, "dir-b", "marker.txt"), []byte("ok"), 0o600))

		catalog := New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
		root := Root{ID: "root", Path: rootPath}
		_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		testutil.FailErr(t, "observe root", err)

		store, err := catalog.Trees.indexStore(t.Context(), "project", root)
		testutil.FailErr(t, "resolve index store", err)
		store.mu.Lock()
		seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, maxPublishedSegments)
		store.mu.Unlock()

		pin, err := store.retainGeneration(headGeneration, true)
		testutil.FailErr(t, "retain head", err)
		defer pin.Release()

		// Exhaust all Catalog descriptor slots so caller A's real compactCandidate
		// fails at the capacity limit, while holding store.mu until caller B joins.
		var held []*descriptors.Lease
		for {
			lease, ok := descriptors.Process().TryAcquire(descriptors.Catalog, descriptors.PrimaryConnectionSlots)
			if !ok {
				break
			}
			held = append(held, lease)
		}
		released := false
		releaseAll := func() {
			if released {
				return
			}
			released = true
			for _, lease := range held {
				lease.Release()
			}
		}
		defer releaseAll()

		store.mu.Lock()
		candDone := make(chan error, 1)
		go func() {
			packed, cerr := store.compaction.compactCandidate(t.Context(), store, pin.value)
			if packed != nil {
				packed.close()
			}
			candDone <- cerr
		}()

		testutil.WaitFor(t, "real compactCandidate registers active flight", func() bool {
			store.compaction.mu.Lock()
			active := store.compaction.active != nil
			store.compaction.mu.Unlock()
			return active
		})

		pubDone := make(chan error, 1)
		go func() {
			_, perr := catalog.Directories.ObserveDirectory(t.Context(), "project", root, "dir-b", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
			pubDone <- perr
		}()

		time.Sleep(20 * time.Millisecond)
		store.mu.Unlock()

		if cerr := <-candDone; !errors.Is(cerr, descriptors.ErrCapacity) {
			t.Fatalf("real compactCandidate err = %v, want descriptors.ErrCapacity", cerr)
		}
		releaseAll()

		if perr := <-pubDone; perr != nil {
			t.Fatalf("waiter B publication err = %v, want nil after caller A candidate hit limit", perr)
		}

		nav, err := catalog.Directories.OpenNavigation(t.Context(), "project", root)
		testutil.FailErr(t, "open navigation", err)
		defer func() { _ = nav.Close() }()
		entry, err := nav.Entry(t.Context(), "dir-b/marker.txt")
		testutil.FailErr(t, "read dir-b marker", err)
		if entry.Path != "dir-b/marker.txt" {
			t.Fatalf("entry = %+v", entry)
		}
	})

	t.Run("checkpoint_failure_does_not_fail_publisher", func(t *testing.T) {
		t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
		rootPath := t.TempDir()
		testutil.FailErr(t, "create dir-b", os.Mkdir(filepath.Join(rootPath, "dir-b"), 0o700))
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(rootPath, "dir-b", "marker.txt"), []byte("ok"), 0o600))

		catalog := New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
		root := Root{ID: "root", Path: rootPath}
		_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		testutil.FailErr(t, "observe root", err)

		store, err := catalog.Trees.indexStore(t.Context(), "project", root)
		testutil.FailErr(t, "resolve index store", err)
		store.mu.Lock()
		seedDummySegments(t, filepath.Dir(store.structureFile), store.structure.segments, maxPublishedSegments)
		store.mu.Unlock()

		pin, err := store.retainGeneration(headGeneration, true)
		testutil.FailErr(t, "retain head", err)
		defer pin.Release()

		var held []*descriptors.Lease
		for {
			lease, ok := descriptors.Process().TryAcquire(descriptors.Catalog, descriptors.PrimaryConnectionSlots)
			if !ok {
				break
			}
			held = append(held, lease)
		}
		released := false
		releaseAll := func() {
			if released {
				return
			}
			released = true
			for _, lease := range held {
				lease.Release()
			}
		}
		defer releaseAll()

		// Freeze publication so checkpoint compaction starts and blocks before
		// attempting to open its workspace, allowing the publisher to join it.
		thaw, err := store.freezeStructurePublication(t.Context())
		testutil.FailErr(t, "freeze publication", err)
		thawed := false
		defer func() {
			if !thawed {
				thaw()
			}
		}()

		cpDone := make(chan error, 1)
		go func() {
			retPin, cpErr := store.compaction.compact(t.Context(), store, pin, false)
			if retPin != nil {
				retPin.Release()
			}
			cpDone <- cpErr
		}()

		testutil.WaitFor(t, "checkpoint flight registers active", func() bool {
			store.compaction.mu.Lock()
			active := store.compaction.active != nil
			store.compaction.mu.Unlock()
			return active
		})

		pubDone := make(chan error, 1)
		go func() {
			_, perr := catalog.Directories.ObserveDirectory(t.Context(), "project", root, "dir-b", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
			pubDone <- perr
		}()

		time.Sleep(25 * time.Millisecond)
		thawed = true
		thaw()

		if cpErr := <-cpDone; !errors.Is(cpErr, descriptors.ErrCapacity) {
			t.Fatalf("checkpoint compaction err = %v, want descriptors.ErrCapacity", cpErr)
		}
		releaseAll()

		if perr := <-pubDone; perr != nil {
			t.Fatalf("publisher err = %v, want nil after checkpoint compaction failed", perr)
		}

		nav, err := catalog.Directories.OpenNavigation(t.Context(), "project", root)
		testutil.FailErr(t, "open navigation", err)
		defer func() { _ = nav.Close() }()
		entry, err := nav.Entry(t.Context(), "dir-b/marker.txt")
		testutil.FailErr(t, "read dir-b marker", err)
		if entry.Path != "dir-b/marker.txt" {
			t.Fatalf("entry = %+v", entry)
		}
	})

	t.Run("shared_head_compaction_failure_reaches_all_waiters", func(t *testing.T) {
		t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
		rootPath := t.TempDir()
		testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(rootPath, "marker.txt"), []byte("ok"), 0o600))

		catalog := New()
		t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
		root := Root{ID: "root", Path: rootPath}
		_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
		testutil.FailErr(t, "observe root", err)

		store, err := catalog.Trees.indexStore(t.Context(), "project", root)
		testutil.FailErr(t, "resolve index store", err)
		pin, err := store.retainGeneration(headGeneration, true)
		testutil.FailErr(t, "retain head", err)
		// Force c.run to fail immediately with pagedview.ErrBudget.
		pin.Generation = headGeneration - 1

		var c sharedCompaction
		c.mu.Lock()
		flight := c.startLocked(t.Context(), store, pin, false, compactionHead)
		c.mu.Unlock()

		errs := make(chan error, 2)
		for range 2 {
			go func() {
				retPin, werr := c.await(t.Context(), store, flight)
				if retPin != nil {
					retPin.Release()
				}
				errs <- werr
			}()
		}
		for range 2 {
			if werr := <-errs; !errors.Is(werr, pagedview.ErrBudget) {
				t.Fatalf("waiter on failed shared head compaction err = %v, want pagedview.ErrBudget", werr)
			}
		}
	})
}

func TestSharedCompactionStartPanicClosesFlight(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootPath := t.TempDir()
	testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(rootPath, "marker.txt"), []byte("ok"), 0o600))

	catalog := New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })
	root := Root{ID: "root", Path: rootPath}
	_, err := catalog.Directories.ObserveDirectory(t.Context(), "project", root, ".", DirectoryRead{Priority: backgroundwork.PriorityInteractive})
	testutil.FailErr(t, "observe root", err)

	store, err := catalog.Trees.indexStore(t.Context(), "project", root)
	testutil.FailErr(t, "resolve index store", err)
	pin, err := store.retainGeneration(headGeneration, true)
	testutil.FailErr(t, "retain head", err)

	var c sharedCompaction
	c.mu.Lock()
	flight := c.startLocked(t.Context(), nil, pin, false, compactionHead)
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	retPin, err := c.await(ctx, store, flight)
	if retPin != nil {
		retPin.Release()
	}
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await after startLocked panic = %v, want compaction failure error", err)
	}
	c.mu.Lock()
	active := c.active
	c.mu.Unlock()
	if active != nil {
		t.Fatal("c.active remained set after startLocked panic")
	}
}
