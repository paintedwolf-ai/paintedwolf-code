package sourcecatalog

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func watchRestoreRoot(t *testing.T, path string) {
	t.Helper()
	repochangetest.Watch(t, path)
	if !repochange.DirWatched(path, ".") {
		t.Fatal("restore fixture has no live watcher")
	}
}

func fixtureStamp(t *testing.T, dir string) DirectoryStamp {
	t.Helper()
	info, err := os.Lstat(dir)
	testutil.FailErr(t, "stat fixture directory", err)
	return directoryStampOf(info)
}

// recordedAfter is a checkpoint time well after stamp's directory last changed,
// so the stamp can vouch for its listing.
func recordedAfter(stamp DirectoryStamp) time.Time {
	return time.Unix(0, entryChangeFloor(stamp)).Add(time.Minute)
}

// writeRestoreCheckpoint seals one root listing with the given stamp and saves
// it where the store restores from, as a file last modified at recorded.
func writeRestoreCheckpoint(t *testing.T, store *indexStore, stamp DirectoryStamp, recorded time.Time, unresolved bool, complete bool) {
	t.Helper()
	builder, err := newStructuralBuilder(store, nil)
	testutil.FailErr(t, "create cached structure", err)
	defer builder.close()
	index := &pagedview.RangeIndex[TreeItem]{Store: builder}
	if unresolved {
		item, err := builder.item(t.Context(), indexNode{path: "unknown", name: "unknown", isDir: true})
		testutil.FailErr(t, "construct unknown cached child", err)
		testutil.FailErr(t, "add unknown cached child", index.SetBatch(t.Context(), []pagedview.RangeItem[TreeItem]{item}))
	}
	observation := DirectoryObservation{Path: ".", Sequence: 1, FirstListed: 1, Complete: complete,
		Observed: time.Now(), Epoch: repochange.CurrentEpoch(store.root.Path), Stamp: stamp}
	testutil.FailErr(t, "save cached root", builder.save(t.Context(), index, observation))
	generation, err := builder.seal(t.Context(), 1)
	testutil.FailErr(t, "seal cached generation", err)
	defer generation.close()
	var encoded bytes.Buffer
	testutil.FailErr(t, "encode cached generation", writeStructuralCheckpoint(t.Context(), &encoded, store.root, generation))
	testutil.FailErr(t, "write cached generation", os.WriteFile(store.structureFile, encoded.Bytes(), 0o600))
	testutil.FailErr(t, "date cached generation", os.Chtimes(store.structureFile, recorded, recorded))
}

func TestStructuralRestoreRequiresCompleteResolvedAndWatchedCoverage(t *testing.T) {
	for _, test := range []struct {
		name       string
		complete   bool
		unresolved bool
		stamped    bool
		watched    bool
		want       bool
	}{
		{name: "incomplete root", stamped: true, watched: true},
		{name: "unknown descendant", complete: true, unresolved: true, stamped: true, watched: true},
		{name: "listing without a stamp", complete: true, watched: true},
		{name: "root outside the watcher", complete: true, stamped: true},
		{name: "complete watched root", complete: true, stamped: true, watched: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := checkpointTestStore(t)
			if test.watched {
				watchRestoreRoot(t, store.root.Path)
			}
			var stamp DirectoryStamp
			if test.stamped {
				stamp = fixtureStamp(t, store.root.Path)
			}
			writeRestoreCheckpoint(t, store, stamp, recordedAfter(stamp), test.unresolved, test.complete)
			restored, stale := store.restoreStructure(t.Context())
			defer store.structure.close()
			if restored != test.want {
				t.Fatalf("restored = %v, want %v", restored, test.want)
			}
			if _, found, err := store.structure.directories.Get(t.Context(), "."); err != nil || found != test.want {
				t.Fatalf("installed root = %v (err %v), want %v", found, err, test.want)
			}
			if len(stale) != 0 {
				t.Fatalf("stale listings = %v, want none for an unchanged root", stale)
			}
		})
	}
}

// A checkpoint whose root moved still restores, because its coverage is real,
// and reports that listing for the first pass to replace.
func TestStructuralRestoreReportsListingsWhoseStampMoved(t *testing.T) {
	store := checkpointTestStore(t)
	watchRestoreRoot(t, store.root.Path)
	moved := DirectoryStamp{Modified: 1, Changed: 1}
	writeRestoreCheckpoint(t, store, moved, recordedAfter(moved), false, true)
	restored, stale := store.restoreStructure(t.Context())
	defer store.structure.close()
	if !restored {
		t.Fatal("a checkpoint with real coverage was discarded instead of revalidated")
	}
	if len(stale) != 1 || stale[0] != "." {
		t.Fatalf("stale listings = %v, want the root whose stamp moved", stale)
	}
	store.mu.Lock()
	queued := len(store.inventory.dirty)
	mark := store.observationMarkLocked(".")
	store.mu.Unlock()
	if queued != 0 {
		t.Fatalf("restore queued %d directories on its own; seeding owns that", queued)
	}
	store.mu.Lock()
	store.invalidateListingsLocked(stale)
	store.mu.Unlock()
	observation, err := store.readObservation(t.Context(), ".")
	testutil.FailErr(t, "read restored root observation", err)
	store.mu.Lock()
	remarked := store.observationMarkLocked(".")
	dirty := len(store.inventory.dirty)
	store.mu.Unlock()
	if remarked <= mark || observation.Invalidation >= remarked || dirty != 1 {
		t.Fatalf("stale listing was not queued: mark %d -> %d, record %d, dirty %d",
			mark, remarked, observation.Invalidation, dirty)
	}
}

// A directory that last changed at or after its checkpoint was written could
// change again in the same filesystem time step without moving its stamp, so
// restore relists it even though the stamp still matches.
func TestStructuralRestoreRelistsRacilyCleanListing(t *testing.T) {
	for _, test := range []struct {
		name   string
		offset time.Duration
		stale  bool
	}{
		{name: "checkpoint written at the directory's change time", offset: 0, stale: true},
		{name: "directory changed after the checkpoint", offset: -time.Second, stale: true},
		{name: "checkpoint written after the change", offset: time.Nanosecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := checkpointTestStore(t)
			watchRestoreRoot(t, store.root.Path)
			stamp := fixtureStamp(t, store.root.Path)
			writeRestoreCheckpoint(t, store, stamp, time.Unix(0, entryChangeFloor(stamp)).Add(test.offset), false, true)
			restored, stale := store.restoreStructure(t.Context())
			defer store.structure.close()
			if !restored {
				t.Fatal("a checkpoint with real coverage was discarded instead of revalidated")
			}
			if got := len(stale) == 1 && stale[0] == "."; got != test.stale {
				t.Fatalf("stale listings = %v, want root relisted %v", stale, test.stale)
			}
		})
	}
}

// A directory with whole-second times recorded later in the same second could
// change again within that second and keep its time, so restore relists it.
func TestStructuralRestoreRelistsWholeSecondStampRecordedInItsSecond(t *testing.T) {
	store := checkpointTestStore(t)
	watchRestoreRoot(t, store.root.Path)
	second := time.Now().Add(-time.Hour).Truncate(time.Second)
	testutil.FailErr(t, "date the root to a whole second", os.Chtimes(store.root.Path, second, second))
	stamp := fixtureStamp(t, store.root.Path)
	if stamp.Modified != second.UnixNano() {
		t.Fatalf("root modified at %d, want the whole second %d", stamp.Modified, second.UnixNano())
	}
	writeRestoreCheckpoint(t, store, stamp, second.Add(950*time.Millisecond), false, true)
	restored, stale := store.restoreStructure(t.Context())
	defer store.structure.close()
	if !restored {
		t.Fatal("a checkpoint with real coverage was discarded instead of revalidated")
	}
	if len(stale) != 1 || stale[0] != "." {
		t.Fatalf("stale listings = %v, want the whole-second root relisted", stale)
	}
}

// A root whose filesystem stamps times from another clock cannot compare them
// with the checkpoint's time, so restore relists it however late the record.
func TestStructuralRestoreRelistsRootOnRemoteClockFilesystem(t *testing.T) {
	store := checkpointTestStore(t)
	store.stores.sharesKernelClock = func(path string) bool { return path != store.root.Path }
	watchRestoreRoot(t, store.root.Path)
	stamp := fixtureStamp(t, store.root.Path)
	writeRestoreCheckpoint(t, store, stamp, recordedAfter(stamp), false, true)
	restored, stale := store.restoreStructure(t.Context())
	defer store.structure.close()
	if !restored {
		t.Fatal("a checkpoint with real coverage was discarded instead of revalidated")
	}
	if len(stale) != 1 || stale[0] != "." {
		t.Fatalf("stale listings = %v, want the root relisted", stale)
	}
}

func TestStructuralRestoreRejectsUnstampedHeaderBeforeReadingPages(t *testing.T) {
	store := checkpointTestStore(t)
	var output bytes.Buffer
	header := structuralCheckpointHeader{Format: structuralFormat, RootPath: []byte(store.root.Path), Generation: 1, Directories: 1,
		RootObservation: DirectoryObservation{Complete: true, Observed: time.Now()}}
	testutil.FailErr(t, "encode unusable header", writeStructuralJSON(&output, 'H', header))
	// No body follows, so only a header rejection can pass.
	testutil.FailErr(t, "write unusable header", os.WriteFile(store.structureFile, output.Bytes(), 0o600))
	if _, err := loadStructuralCheckpoint(t.Context(), store, true); err == nil {
		t.Fatal("a checkpoint with no directory stamp was decoded")
	}
}

// A checkpoint written by one engine restores in the next, under a different
// project and root id, keeping every directory whose stamp still matches and
// relisting only the ones that changed while nothing was running.
func TestStructuralCheckpointRestoresAcrossEnginesByDirectoryStamp(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	rootPath := t.TempDir()
	treeDir := t.TempDir()
	for _, rel := range []string{"src/a.txt", "src/deep/b.txt", "other/c.txt"} {
		writeIndexFile(t, rootPath, rel, "content")
	}
	dirs := []string{".", "src", "src/deep", "other"}
	// Date the fixture's directories before the checkpoint so their stamps are
	// not racily clean against it.
	settled := time.Now().Add(-time.Hour)
	for _, dir := range dirs {
		testutil.FailErr(t, "date fixture directory", os.Chtimes(filepath.Join(rootPath, dir), settled, settled))
	}
	watchRestoreRoot(t, rootPath)

	first := New()
	first.Trees.treeDir = treeDir
	firstRoot := Root{ID: "r1", Path: rootPath}
	testutil.FailErr(t, "start first inventory", first.Directories.WarmNavigation(t.Context(), "p1", firstRoot))
	testutil.FailErr(t, "await first inventory", first.Directories.AwaitNavigation(t.Context(), "p1", firstRoot))
	firstStore, err := first.Trees.indexStore(t.Context(), "p1", firstRoot)
	testutil.FailErr(t, "open first store", err)
	before := make(map[string]DirectoryObservation, len(dirs))
	testutil.WaitFor(t, "every directory listing records its stamp", func() bool {
		for _, dir := range dirs {
			observation, err := firstStore.readObservation(t.Context(), dir)
			testutil.FailErr(t, "read first observation", err)
			if !observation.Stamp.known() {
				return false
			}
			before[dir] = observation
		}
		return true
	})
	_, err = firstStore.checkpointStructure(t.Context())
	testutil.FailErr(t, "write checkpoint", err)
	checkpoint, err := loadStructuralCheckpoint(t.Context(), firstStore, true)
	testutil.FailErr(t, "load persisted checkpoint", err)
	for _, dir := range dirs {
		record, found, err := checkpoint.directories.Get(t.Context(), dir)
		testutil.FailErr(t, "read persisted directory", err)
		if !found {
			t.Fatalf("checkpoint omitted %q", dir)
		}
		before[dir] = record.observation
	}
	checkpoint.close()
	testutil.FailErr(t, "drain first engine", first.Drain(context.Background()))

	// One directory changes while no engine is running. Directory times tick
	// coarsely, so the entry is created again until the stamp has moved.
	otherDir := filepath.Join(rootPath, "other")
	testutil.WaitFor(t, "the changed directory's stamp moves past the checkpoint", func() bool {
		added := filepath.Join(otherDir, "d.txt")
		if err := os.Remove(added); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "remove the added file", err)
		}
		testutil.FailErr(t, "add a file while nothing runs", os.WriteFile(added, []byte("content"), 0o600))
		info, err := os.Stat(otherDir)
		testutil.FailErr(t, "stat the changed directory", err)
		return directoryStampOf(info) != before["other"].Stamp
	})

	second := New()
	second.Trees.treeDir = treeDir
	secondRoot := Root{ID: "r2", Path: rootPath}
	t.Cleanup(func() { testutil.FailErr(t, "drain second engine", second.Drain(context.Background())) })
	testutil.FailErr(t, "start second inventory", second.Directories.WarmNavigation(t.Context(), "p2", secondRoot))
	testutil.FailErr(t, "await second inventory", second.Directories.AwaitNavigation(t.Context(), "p2", secondRoot))
	secondStore, err := second.Trees.indexStore(t.Context(), "p2", secondRoot)
	testutil.FailErr(t, "open second store", err)
	for _, dir := range []string{".", "src", "src/deep"} {
		after, err := secondStore.readObservation(t.Context(), dir)
		testutil.FailErr(t, "read restored observation", err)
		if after.Sequence != before[dir].Sequence || after.Entries != before[dir].Entries {
			t.Fatalf("unchanged %q was relisted: %+v, checkpointed %+v", dir, after, before[dir])
		}
	}
	changed, err := secondStore.readObservation(t.Context(), "other")
	testutil.FailErr(t, "read relisted observation", err)
	if changed.Sequence <= before["other"].Sequence || changed.Entries != 2 || !changed.Complete {
		t.Fatalf("changed directory was not relisted: %+v, checkpointed %+v", changed, before["other"])
	}
	navigation, err := second.Directories.OpenNavigation(t.Context(), "p2", secondRoot)
	testutil.FailErr(t, "open restored navigation", err)
	defer func() { _ = navigation.Close() }()
	if _, err := navigation.Entry(t.Context(), "other/d.txt"); err != nil {
		t.Fatalf("file added while no engine ran is missing after restore: %v", err)
	}
}
