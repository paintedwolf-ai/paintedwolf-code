package layeredfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDirtyBackingFilesFlushedAtCheckpointBarrierWithZeroPerOpFlushes(t *testing.T) {
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	backing := filepath.Join(tmp, "backing")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	testutil.FailErr(t, "mkdir backing", os.MkdirAll(backing, 0o700))
	testutil.FailErr(t, "seed lower1", os.WriteFile(filepath.Join(trunk, "lower1.txt"), []byte("seed-1\n"), 0o644))
	testutil.FailErr(t, "seed lower2", os.WriteFile(filepath.Join(trunk, "lower2.txt"), []byte("seed-2\n"), 0o644))

	core, err := New(Config{
		ViewID:     "view-ruling8-dirty-flush",
		BackingDir: backing,
		Roots:      []RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })

	q := func(rel string) QualifiedPath { return QualifiedPath{RootID: "primary", Rel: rel} }

	// 1. Mutate and close working/base files; verify 0 per-operation flushes.
	_, err = core.WriteFile(q("created_closed.txt"), []byte("created\n"), 0o644)
	testutil.FailErr(t, "WriteFile created_closed.txt", err)

	// Copy-up lower1.txt (captures base-1 and writes work-2), then close handle.
	h1, _, err := core.Open(q("lower1.txt"), OpenReadWrite, 0)
	testutil.FailErr(t, "Open lower1.txt", err)
	_, err = core.WriteHandle(h1, []byte("mutated-1\n"), 0)
	testutil.FailErr(t, "WriteHandle lower1.txt", err)
	testutil.FailErr(t, "SyncHandle lower1.txt", core.SyncHandle(h1))
	testutil.FailErr(t, "CloseHandle lower1.txt", core.CloseHandle(h1))

	// Truncate lower2.txt (captures base-2 and truncates work-3).
	_, err = core.SetAttr(q("lower2.txt"), SetAttrRequest{Size: new(int64(2))})
	testutil.FailErr(t, "Truncate lower2.txt", err)

	// Keep one open writable handle to verify it is flushed once like a closed file.
	hOpen, _, err := core.Open(q("still_open.txt"), OpenReadWrite|OpenCreate|OpenExclusive, 0o644)
	testutil.FailErr(t, "CreateFile still_open.txt", err)
	_, err = core.WriteHandle(hOpen, []byte("open-payload\n"), 0)
	testutil.FailErr(t, "WriteHandle still_open.txt", err)
	defer func() { _ = core.CloseHandle(hOpen) }()

	if got := core.Stats().Flushes; got != 0 {
		t.Fatalf("expected 0 flushes during mutations and client sync, got %d", got)
	}

	core.mu.RLock()
	dirtyBefore := len(core.state.dirtyBackingFiles)
	core.mu.RUnlock()
	// Expected dirty files: work for created_closed.txt, base+work for lower1.txt, base+work for
	// lower2.txt, work for still_open.txt = 6.
	if dirtyBefore != 6 {
		t.Fatalf("expected 6 dirty backing files tracked before barrier, got %d", dirtyBefore)
	}

	// 2. Acquire checkpoint barrier: flushes 6 changed files + 3 backing dirs = 9 flushes.
	tok, err := core.BeginCheckpointBarrier(t.Context())
	testutil.FailErr(t, "BeginCheckpointBarrier 1", err)
	testutil.FailErr(t, "EndCheckpointBarrier 1", core.EndCheckpointBarrier(tok))

	afterFirstBarrier := core.Stats().Flushes
	if afterFirstBarrier != 9 {
		t.Fatalf("expected 9 flushes at first barrier (6 changed files + 3 dirs), got %d", afterFirstBarrier)
	}

	core.mu.RLock()
	dirtyAfter := len(core.state.dirtyBackingFiles)
	core.mu.RUnlock()
	if dirtyAfter != 0 {
		t.Fatalf("expected dirtyBackingFiles cleared after barrier, got %d", dirtyAfter)
	}

	// 3. Second barrier without new writes flushes only the 3 backing dirs.
	tok2, err := core.BeginCheckpointBarrier(t.Context())
	testutil.FailErr(t, "BeginCheckpointBarrier 2", err)
	testutil.FailErr(t, "EndCheckpointBarrier 2", core.EndCheckpointBarrier(tok2))

	if delta := core.Stats().Flushes - afterFirstBarrier; delta != 3 {
		t.Fatalf("expected 3 flushes on second barrier (3 dirs), got %d", delta)
	}
}

func TestDirtyBackingFlushRetainsFailedFileAndRetiresSucceeded(t *testing.T) {
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	backing := filepath.Join(tmp, "backing")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	testutil.FailErr(t, "mkdir backing", os.MkdirAll(backing, 0o700))

	var failTarget string
	core, err := New(Config{
		ViewID:     "view-ruling8-partial-fail",
		BackingDir: backing,
		Roots:      []RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
		FaultHooks: &FaultHooks{
			JournalSyncHook: func(phase string) error {
				if failTarget != "" && phase == "dirty_backing:"+failTarget {
					return errors.New("injected dirty backing sync failure")
				}
				return nil
			},
		},
	})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })

	q := func(rel string) QualifiedPath { return QualifiedPath{RootID: "primary", Rel: rel} }
	_, err = core.WriteFile(q("alpha.txt"), []byte("alpha\n"), 0o644)
	testutil.FailErr(t, "WriteFile alpha.txt", err)
	_, err = core.WriteFile(q("beta.txt"), []byte("beta\n"), 0o644)
	testutil.FailErr(t, "WriteFile beta.txt", err)

	core.mu.RLock()
	alphaNode := core.state.nodesByID[core.state.pathIndex[q("alpha.txt")]]
	betaNode := core.state.nodesByID[core.state.pathIndex[q("beta.txt")]]
	alphaBacking := alphaNode.flags.backingPath
	betaBacking := betaNode.flags.backingPath
	core.mu.RUnlock()

	failTarget = betaBacking
	if err := flushBackingState(t.Context(), core); err == nil {
		t.Fatalf("expected flushBackingState to return injected error for %s", betaBacking)
	}

	core.mu.RLock()
	_, alphaStillDirty := core.state.dirtyBackingFiles[alphaBacking]
	_, betaStillDirty := core.state.dirtyBackingFiles[betaBacking]
	core.mu.RUnlock()
	if alphaStillDirty {
		t.Fatalf("expected succeeded file %s to be retired from dirtyBackingFiles", alphaBacking)
	}
	if !betaStillDirty {
		t.Fatalf("expected failed file %s to remain in dirtyBackingFiles", betaBacking)
	}

	// Clearing the fault and flushing again retires the remaining failed file.
	failTarget = ""
	testutil.FailErr(t, "retry flushBackingState", flushBackingState(t.Context(), core))
	core.mu.RLock()
	remaining := len(core.state.dirtyBackingFiles)
	core.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining dirtyBackingFiles after retry, got %d", remaining)
	}
}

func TestDirtyBackingFlushPreservesNewerGenerationDuringInFlightFlush(t *testing.T) {
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	backing := filepath.Join(tmp, "backing")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	testutil.FailErr(t, "mkdir backing", os.MkdirAll(backing, 0o700))

	var core *Core
	var targetBacking string
	var bumpedGen uint64
	core, err := New(Config{
		ViewID:     "view-ruling8-generation-race",
		BackingDir: backing,
		Roots:      []RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
		FaultHooks: &FaultHooks{
			JournalSyncHook: func(phase string) error {
				if targetBacking != "" && strings.HasPrefix(phase, "dirty_backing:") && phase == "dirty_backing:"+targetBacking {
					// Simulate a concurrent write dirtying the same backing file with a newer generation
					// while flushBackingState is in flight outside c.mu.
					core.mu.Lock()
					markDirtyBackingFileLocked(core, targetBacking)
					bumpedGen = core.state.dirtyBackingFiles[targetBacking]
					core.mu.Unlock()
				}
				return nil
			},
		},
	})
	testutil.FailErr(t, "New Core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })

	q := func(rel string) QualifiedPath { return QualifiedPath{RootID: "primary", Rel: rel} }
	_, err = core.WriteFile(q("concurrent.txt"), []byte("v1\n"), 0o644)
	testutil.FailErr(t, "WriteFile concurrent.txt", err)

	core.mu.RLock()
	node := core.state.nodesByID[core.state.pathIndex[q("concurrent.txt")]]
	targetBacking = node.flags.backingPath
	initialGen := core.state.dirtyBackingFiles[targetBacking]
	core.mu.RUnlock()

	testutil.FailErr(t, "flushBackingState", flushBackingState(t.Context(), core))
	if bumpedGen <= initialGen {
		t.Fatalf("expected bumped generation > initial generation (%d <= %d)", bumpedGen, initialGen)
	}

	core.mu.RLock()
	gotGen, stillDirty := core.state.dirtyBackingFiles[targetBacking]
	core.mu.RUnlock()
	if !stillDirty || gotGen != bumpedGen {
		t.Fatalf("expected newer generation %d to be preserved in dirtyBackingFiles, got stillDirty=%v gen=%d",
			bumpedGen, stillDirty, gotGen)
	}
}

// The barrier holds writes only for the files written after the flush before it. A failure or a
// cancellation of that first flush ends the checkpoint before any write is held.
func TestBarrierHoldsWritesOnlyForFilesChangedSinceTheFirstFlush(t *testing.T) {
	refused := errors.New("disk refused the flush")
	for name, want := range map[string]error{"written meanwhile": nil, "flush fails": refused, "canceled": context.Canceled} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var core *Core
			var before, held []string
			inFirstFlush := func() error { return nil }
			core, err := New(Config{
				ViewID: "view-first-flush", BackingDir: filepath.Join(t.TempDir(), "backing"),
				Roots: []RootSpec{{ID: "primary", Label: "primary", TrunkPath: t.TempDir(), IsPrimary: true}},
				FaultHooks: &FaultHooks{JournalSyncHook: func(phase string) error {
					path, isFile := strings.CutPrefix(phase, "dirty_backing:")
					if !isFile {
						return nil
					}
					if core.barrier.holding() {
						held = append(held, path)
						return nil
					}
					if before = append(before, path); len(before) == 3 {
						return inFirstFlush()
					}
					return nil
				}},
			})
			testutil.FailErr(t, "New Core", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			write := func(rel, content string) string {
				q := QualifiedPath{RootID: "primary", Rel: rel}
				_, err := core.WriteFile(q, []byte(content), 0o644)
				testutil.FailErr(t, "write "+rel, err)
				core.mu.RLock()
				defer core.mu.RUnlock()
				return core.state.nodesByID[core.state.pathIndex[q]].flags.backingPath
			}
			files := []string{write("a", "1"), write("b", "1"), write("c", "1"), write("d", "1")}
			slices.Sort(files)

			var since []string
			inFirstFlush = func() error {
				switch name {
				case "flush fails":
					return refused
				case "canceled":
					cancel()
				default:
					// One file is new, one was flushed already.
					since = []string{write("a", "2"), write("new", "1")}
					slices.Sort(since)
				}
				return nil
			}
			token, err := core.BeginCheckpointBarrier(ctx)
			if !errors.Is(err, want) || (err == nil) != (want == nil) {
				t.Fatalf("begin = %v, want %v", err, want)
			}
			if want != nil {
				if len(held) != 0 || core.barrier.holding() {
					t.Fatalf("held files %v after a first flush that ended with %v", held, err)
				}
				return
			}
			if !slices.Equal(before, files) || !slices.Equal(held, since) {
				t.Fatalf("flushed %v before the hold and %v in it, want %v and %v", before, held, files, since)
			}
			testutil.FailErr(t, "end barrier", core.EndCheckpointBarrier(token))
		})
	}
}
