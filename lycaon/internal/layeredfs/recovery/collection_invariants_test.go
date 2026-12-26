package recovery_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// collectedWorker is a worker that published one checkpoint, cp-<name>.
type collectedWorker struct {
	name   string
	parent string
	files  map[string]string
}

func (w collectedWorker) checkpointID() string { return "cp-" + w.name }

// collectedWorkers holds a chain of three and an independent worker whose file has the bytes of the
// chain's first.
func collectedWorkers() []collectedWorker {
	return []collectedWorker{
		{name: "first", files: map[string]string{"app.go": "first\n", "shared.txt": "shared\n"}},
		{name: "second", parent: "first", files: map[string]string{"app.go": "second\n"}},
		{name: "third", parent: "second", files: map[string]string{"third.txt": "third\n"}},
		{name: "apart", files: map[string]string{"apart.txt": "apart\n", "copy.txt": "shared\n"}},
	}
}

func publishCollectedWorker(t *testing.T, fx *recoveryFixture, w collectedWorker) {
	t.Helper()
	view, err := fx.mountedAdp.Prepare(t.Context(), fx.prepareRequest("view-"+w.name))
	testutil.FailErr(t, "prepare view", err)
	for rel, content := range w.files {
		_, err := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, []byte(content), 0o644)
		testutil.FailErr(t, "write "+rel, err)
	}
	var parents []string
	if w.parent != "" {
		parents = []string{"cp-" + w.parent}
	}
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: view.Core, Store: fx.cpStore, WorkerID: w.name, TaskID: "task", ProjectID: "project", SourceGeneration: "gen-1",
		SelectedRoots:     []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		ParentCheckpoints: parents,
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(ctx context.Context, id string, blobs, gitObjects []string) error {
				return fx.coord.CommitCheckpointRetention(ctx, w.name, id, blobs, gitObjects, nil)
			},
		},
	})
	testutil.FailErr(t, "new publisher", err)
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: w.checkpointID()})
	testutil.FailErr(t, "publish", err)
	testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion, WorkerID: w.name, ViewID: view.ViewID, TaskID: "task", ProjectID: "project",
		AdapterID: fx.mountedAdp.ID(), LastPublishedCheckpointID: w.checkpointID(), ParentCheckpointIDs: parents,
	}))
	testutil.FailErr(t, "record landing", fx.coord.RecordCheckpointLanded(recovery.LandingReceipt{
		CheckpointID: w.checkpointID(), WorkerID: w.name, ProjectID: "project",
	}))
	_, err = fx.mountedAdp.Release(t.Context(), view.ViewID)
	testutil.FailErr(t, "release view", err)
}

// storedNames lists what dir holds, without the given suffix.
func storedNames(t *testing.T, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list "+dir, err)
	names := []string{}
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), suffix))
	}
	slices.Sort(names)
	return names
}

func TestCollectionLeavesExactlyWhatIsReferenced(t *testing.T) {
	t.Parallel()
	workers := collectedWorkers()
	for released := range 1 << len(workers) {
		t.Run(fmt.Sprintf("released-%04b", released), func(t *testing.T) {
			t.Parallel()
			fx := newRecoveryFixture(t)
			byName := map[string]collectedWorker{}
			for _, w := range workers {
				publishCollectedWorker(t, fx, w)
				byName[w.name] = w
			}
			wantCheckpoints, wantBlobs := map[string]bool{}, map[string]bool{}
			for i, w := range workers {
				if released&(1<<i) != 0 {
					testutil.FailErr(t, "release "+w.name, fx.coord.ReleaseWorkerResult(w.name))
					continue
				}
				for held := w.name; held != ""; held = byName[held].parent {
					wantCheckpoints["cp-"+held] = true
				}
			}
			for id := range wantCheckpoints {
				manifest, err := fx.cpStore.LoadManifest(id)
				testutil.FailErr(t, "load manifest before collection", err)
				for _, entry := range manifest.Entries {
					for _, sha := range []string{entry.Final.SHA256, entry.Base.SHA256} {
						if sha != "" {
							wantBlobs[sha] = true
						}
					}
				}
			}

			_, err := fx.coord.CollectGarbage(t.Context())
			testutil.FailErr(t, "collect", err)

			store, records := fx.cpStore.RootDir(), filepath.Join(fx.baseDir, "recovery")
			for what, listed := range map[string][]string{
				"checkpoint folders": storedNames(t, filepath.Join(store, "checkpoints"), ""),
				"retention records":  storedNames(t, filepath.Join(store, "retention"), ".json"),
				"landing receipts":   storedNames(t, filepath.Join(records, "landings"), ".json"),
				"inventory entries":  inventoriedCheckpoints(t, fx),
			} {
				if want := sortedKeys(wantCheckpoints); !slices.Equal(listed, want) {
					t.Errorf("%s = %v, want %v", what, listed, want)
				}
			}
			for _, sha := range storedNames(t, filepath.Join(store, "blobs"), "") {
				if !wantBlobs[sha] {
					t.Errorf("unreferenced blob %s remains", sha)
				}
			}
			for id := range wantCheckpoints {
				if _, err := fx.cpStore.LoadManifest(id); err != nil {
					t.Errorf("referenced checkpoint %s is no longer whole: %v", id, err)
				}
			}
			latest, err := fx.cpStore.LatestCheckpointID()
			if errors.Is(err, checkpoint.ErrCheckpointNotFound) {
				return
			}
			testutil.FailErr(t, "read latest", err)
			if !wantCheckpoints[latest] {
				t.Errorf("latest names the collected checkpoint %s", latest)
			}
		})
	}
}

func inventoriedCheckpoints(t *testing.T, fx *recoveryFixture) []string {
	t.Helper()
	inventory, err := fx.coord.LoadInventory()
	testutil.FailErr(t, "load inventory", err)
	ids := map[string]bool{}
	for _, entry := range inventory.Entries {
		if entry.CheckpointID != "" {
			ids[entry.CheckpointID] = true
		}
	}
	return sortedKeys(ids)
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// treeContent maps every file below the given folders to its bytes.
func treeContent(t *testing.T, dirs ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range dirs {
		testutil.FailErr(t, "walk", filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			out[path] = string(raw)
			return err
		}))
	}
	return out
}

func TestCollectionRemovesNothingWhileARecordIsUnreadable(t *testing.T) {
	t.Parallel()
	for name, path := range map[string]func(store, records string) string{
		"journal":          func(_, records string) string { return filepath.Join(records, "journals", "second.json") },
		"claim":            func(_, records string) string { return filepath.Join(records, "retention", "claim-cp-cp-second.json") },
		"manifest":         func(store, _ string) string { return filepath.Join(store, "checkpoints", "cp-second", "manifest.json") },
		"retention record": func(store, _ string) string { return filepath.Join(store, "retention", "cp-second.json") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := newRecoveryFixture(t)
			for _, w := range collectedWorkers() {
				publishCollectedWorker(t, fx, w)
			}
			testutil.FailErr(t, "release", fx.coord.ReleaseWorkerResult("apart"))
			store, records := fx.cpStore.RootDir(), filepath.Join(fx.baseDir, "recovery")
			unreadable := path(store, records)
			testutil.FailErr(t, "drop record", os.Remove(unreadable))
			testutil.FailErr(t, "damage record", os.WriteFile(unreadable, []byte("{"), 0o600))
			before := treeContent(t, store, records)

			_, err := fx.coord.CollectGarbage(t.Context())
			if err == nil || !strings.Contains(err.Error(), "second") {
				t.Fatalf("collection error = %v, want one naming the unreadable record", err)
			}
			if evictErr := fx.coord.EvictCheckpoint(t.Context(), "cp-apart"); evictErr == nil || !strings.Contains(evictErr.Error(), "second") {
				t.Fatalf("eviction error = %v, want one naming the unreadable record", evictErr)
			}
			after := treeContent(t, store, records)
			for file, content := range before {
				if after[file] != content {
					t.Errorf("collection changed %s", file)
				}
			}
		})
	}
}
