package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
)

type recordingWatchInventory struct {
	mu       sync.Mutex
	requests []sourceledger.InventoryRequest
	observed []sourceledger.PathRef
	onObs    func(context.Context)
	obsOnce  sync.Once
}

func (r *recordingWatchInventory) EnsureInventory(_ context.Context, req sourceledger.InventoryRequest) error {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	return nil
}

func (*recordingWatchInventory) SuspendInventory(context.Context, string) (func(), error) {
	return func() {}, nil
}

func (*recordingWatchInventory) InventoryState(context.Context, string, sourcebranch.ID, int) (sourceledger.InventoryState, error) {
	return sourceledger.InventoryState{Phase: sourceledger.InventoryReady, Complete: true}, nil
}

func (*recordingWatchInventory) HeadMovedSincePass(context.Context, string, []sourceledger.RootSpec) bool {
	return true
}

func (r *recordingWatchInventory) ObservePaths(ctx context.Context, _ string, _ []sourceledger.RootSpec, refs []sourceledger.PathRef) (int, error) {
	r.mu.Lock()
	r.observed = append(r.observed, refs...)
	r.mu.Unlock()
	if r.onObs != nil {
		r.obsOnce.Do(func() { r.onObs(ctx) })
	}
	return len(refs), nil
}

func (r *recordingWatchInventory) resetRequests() {
	r.mu.Lock()
	r.requests = nil
	r.mu.Unlock()
}

func (r *recordingWatchInventory) snapshotRequests() []sourceledger.InventoryRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sourceledger.InventoryRequest(nil), r.requests...)
}

func (r *recordingWatchInventory) snapshotObserved() []sourceledger.PathRef {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sourceledger.PathRef(nil), r.observed...)
}

func waitWatchIdle(t *testing.T, watch *Watch) {
	t.Helper()
	testutil.FailErr(t, "wait watch", watch.Wait(t.Context()))
	for watch.Busy() {
		testutil.FailErr(t, "wait watch idle", watch.Wait(t.Context()))
	}
}

// controlWatchStreams lets only the test report changes in roots. macOS can
// report the creation of a folder seconds into its watch, and that turns every
// change waiting with it into one rescan.
func controlWatchStreams(t *testing.T, roots ...string) {
	t.Helper()
	for _, root := range roots {
		repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	}
}

// settleWatchOpening delivers the rescan that opens the watch of each root, so
// that a later change is a batch of its own.
func settleWatchOpening(t *testing.T, watch *Watch, roots ...string) {
	t.Helper()
	for _, root := range roots {
		if status := repochange.SettleRootStatus(t.Context(), root, 5*time.Second); status != repochange.SettleQuiet {
			t.Fatalf("watch opening of %s settled as %v", root, status)
		}
	}
	testutil.FailErr(t, "deliver opening rescans", watch.watches.Wait(t.Context()))
}

func publishContentChange(t *testing.T, root, path string) {
	t.Helper()
	repochangetest.Publish(t, repochange.Event{
		ProjectDir: root,
		Kind:       repochange.WorktreeChanged,
		Changes:    []repochange.WorktreeChange{{Path: path, Kind: repochange.WorktreeChangeContent, Source: repochange.SourceWatcher}},
	})
}

func TestWatchReplacementTransfersPendingBatchWithoutDeadlock(t *testing.T) {
	callers := []string{"bindWorkspaceWatch", "RebindProjectWatch"}
	events := []struct {
		name string
		kind repochange.Kind
	}{
		{name: "resync", kind: repochange.IndexChanged},
		{name: "head_moved", kind: repochange.HeadMoved},
	}

	for _, caller := range callers {
		for _, ev := range events {
			t.Run(caller+"/"+ev.name, func(t *testing.T) {
				inv := &recordingWatchInventory{}
				server := newSourceHandlerFixture(t, func(d *Deps) {
					d.WatchNeedsSeed = func(string) bool { return false }
					d.SourceInventory = inv
				})
				rootA, rootB := t.TempDir(), t.TempDir()
				p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootA)
				testutil.FailErr(t, "create project", err)
				t.Cleanup(func() {
					_ = sourcefeed.StopProjectWatch(context.Background(), p.ID)
					for _, root := range []string{rootA, rootB} {
						_ = sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), root)
					}
				})

				if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
					t.Fatal("initial watch binding failed")
				}
				waitWatchIdle(t, server.Watch)
				inv.resetRequests()

				_, err = server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: rootB})
				testutil.FailErr(t, "attach second root", err)
				pUpdated, err := server.Watch.ProjectRegistry.Get(t.Context(), p.ID)
				testutil.FailErr(t, "get updated project", err)

				// Queue a pending resync or head move on rootA so it is waiting
				// in the converger when the watch is replaced.
				repochangetest.Publish(t, repochange.Event{
					ProjectDir: rootA,
					Kind:       ev.kind,
					Source:     repochange.SourceWatcher,
				})

				done := make(chan error, 1)
				go func() {
					if caller == "bindWorkspaceWatch" {
						if !server.Watch.ensureWorkspaceWatch(t.Context(), pUpdated) {
							done <- context.Canceled
							return
						}
						done <- nil
						return
					}
					done <- server.Watch.RebindProjectWatch(t.Context(), pUpdated)
				}()

				select {
				case replaceErr := <-done:
					testutil.FailErr(t, "replace watch", replaceErr)
				case <-time.After(10 * time.Second):
					t.Fatalf("%s deadlocked during replacement with pending %s", caller, ev.name)
				}

				waitWatchIdle(t, server.Watch)
				testutil.FailErr(t, "stop project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))

				reqs := inv.snapshotRequests()
				oldCount, newCount := 0, 0
				for _, req := range reqs {
					if len(req.Roots) == 1 {
						oldCount++
					} else if len(req.Roots) == 2 && req.RootsGeneration == pUpdated.RootsGeneration {
						newCount++
					}
				}
				if oldCount != 0 {
					t.Fatalf("old watch observer ran inventory %d times for stale roots", oldCount)
				}
				if newCount < 1 {
					t.Fatalf("inventory runs for new folders = %d, want >= 1", newCount)
				}
			})
		}
	}
}

func TestWatchReplacementFiltersPendingPathsToKeptFolders(t *testing.T) {
	inv := &recordingWatchInventory{}
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.SourceInventory = inv
	})
	rootKeep, rootDetach := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write keep.txt", os.WriteFile(filepath.Join(rootKeep, "keep.txt"), []byte("keep\n"), 0o600))
	testutil.FailErr(t, "write detach.txt", os.WriteFile(filepath.Join(rootDetach, "detach.txt"), []byte("detach\n"), 0o600))

	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootKeep)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), p.ID)
		for _, root := range []string{rootKeep, rootDetach} {
			_ = sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), root)
		}
	})
	_, err = server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: rootDetach})
	testutil.FailErr(t, "attach second root", err)
	pBoth, err := server.Watch.ProjectRegistry.Get(t.Context(), p.ID)
	testutil.FailErr(t, "get project with both roots", err)
	keepRootID := pBoth.Roots[0].ID
	detachRootID := pBoth.Roots[1].ID

	if !server.Watch.ensureWorkspaceWatch(t.Context(), pBoth) {
		t.Fatal("initial watch binding failed")
	}
	waitWatchIdle(t, server.Watch)

	// Queue waiting paths in both folders, then detach rootDetach and replace.
	publishContentChange(t, rootKeep, "keep.txt")
	publishContentChange(t, rootDetach, "detach.txt")

	_, err = server.Watch.ProjectRegistry.DetachRoot(t.Context(), p.ID, detachRootID)
	testutil.FailErr(t, "detach root", err)
	pKept, err := server.Watch.ProjectRegistry.Get(t.Context(), p.ID)
	testutil.FailErr(t, "get project after detach", err)
	testutil.FailErr(t, "rebind project watch", server.Watch.RebindProjectWatch(t.Context(), pKept))
	waitWatchIdle(t, server.Watch)
	testutil.FailErr(t, "stop project watch", server.Watch.StopProjectWatch(t.Context(), p.ID))

	observed := inv.snapshotObserved()
	sawKeep, sawDetach := false, false
	for _, ref := range observed {
		if ref.RootID == keepRootID && ref.Path == "keep.txt" {
			sawKeep = true
		}
		if ref.RootID == detachRootID || ref.Path == "detach.txt" {
			sawDetach = true
		}
	}
	if !sawKeep {
		t.Fatalf("kept folder path keep.txt did not reach new observer; observed=%+v", observed)
	}
	if sawDetach {
		t.Fatalf("detached folder path detach.txt was recorded; observed=%+v", observed)
	}
}

func TestWatchReplacementReturnsWhileDeliveryHeldAndStopWaits(t *testing.T) {
	entered, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	inv := &recordingWatchInventory{
		onObs: func(context.Context) {
			close(entered)
			<-held
		},
	}
	server := newSourceHandlerFixture(t, func(d *Deps) {
		d.WatchNeedsSeed = func(string) bool { return false }
		d.SourceInventory = inv
	})
	rootA, rootB := t.TempDir(), t.TempDir()
	controlWatchStreams(t, rootA, rootB)
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, rootA)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), p.ID)
		for _, root := range []string{rootA, rootB} {
			_ = sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), root)
		}
	})
	_, err = server.Watch.ProjectRegistry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: rootB})
	testutil.FailErr(t, "attach second root", err)
	pBoth, err := server.Watch.ProjectRegistry.Get(t.Context(), p.ID)
	testutil.FailErr(t, "get project with both roots", err)
	detachRootID := pBoth.Roots[1].ID

	if !server.Watch.ensureWorkspaceWatch(t.Context(), pBoth) {
		t.Fatal("initial watch binding failed")
	}
	settleWatchOpening(t, server.Watch, rootA, rootB)
	waitWatchIdle(t, server.Watch)

	// Hold an active delivery inside ObservePaths.
	testutil.FailErr(t, "write trigger file", os.WriteFile(filepath.Join(rootA, "held.txt"), []byte("held\n"), 0o600))
	publishContentChange(t, rootA, "held.txt")
	repochangetest.AwaitDeliveryHeld(t, entered, release)

	// Replacement must return immediately while the old delivery is still held.
	_, err = server.Watch.ProjectRegistry.DetachRoot(t.Context(), p.ID, detachRootID)
	testutil.FailErr(t, "detach root", err)
	pRemaining, err := server.Watch.ProjectRegistry.Get(t.Context(), p.ID)
	testutil.FailErr(t, "get project after detach", err)
	testutil.FailErr(t, "rebind during held delivery", server.Watch.RebindProjectWatch(t.Context(), pRemaining))

	// While the delivery is held, a stop with a short limit ends with the limit's error.
	stopCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := server.Watch.StopProjectWatch(stopCtx, p.ID); !errors.Is(err, context.DeadlineExceeded) {
		release()
		t.Fatalf("StopProjectWatch with short deadline while delivery held = %v, want context.DeadlineExceeded", err)
	}
	// After the delivery is released, a new stop succeeds.
	release()
	testutil.FailErr(t, "stop project watch after delivery released", server.Watch.StopProjectWatch(t.Context(), p.ID))
}
