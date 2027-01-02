package recovery_test

import (
	"bytes"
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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func releaseWorker(t *testing.T, c *recovery.Coordinator, worker string) error {
	t.Helper()
	proof, err := c.ProveWorkerRelease(t.Context(), worker, nil)
	if err != nil {
		return err
	}
	return c.ReleaseWorkerResult(proof)
}

func disconnectedStorage(t *testing.T, backing string) {
	t.Helper()
	root := layeredfs.RootSpec{ID: "primary", Label: "primary", TrunkPath: t.TempDir(), IsPrimary: true}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: backing, Roots: []layeredfs.RootSpec{root}})
	testutil.FailErr(t, "prepare storage", err)
	testutil.FailErr(t, "disconnect storage", core.ReleaseView())
}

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
					testutil.FailErr(t, "release "+w.name, releaseWorker(t, fx.coord, w.name))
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
					for _, cand := range entry.CandidateBases {
						if cand.SHA256 != "" {
							wantBlobs[cand.SHA256] = true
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

	t.Run("preserves_candidate_base_blobs_while_referenced", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		candBytes := []byte("candidate-base-payload-for-gc\n")
		candSHA, _, err := fx.cpStore.WriteBlobBytes(candBytes)
		testutil.FailErr(t, "WriteBlobBytes candidate", err)
		candSize := int64(len(candBytes))

		view, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-cand"))
		testutil.FailErr(t, "prepare view-cand", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, view.ViewID) }()
		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
		_, err = view.Core.WriteFile(qp, []byte("package main // with-cand\n"), 0o644)
		testutil.FailErr(t, "write app.go", err)

		pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core:             view.Core,
			Store:            fx.cpStore,
			WorkerID:         "worker-cand",
			TaskID:           "t-cand",
			ProjectID:        "p-cand",
			SourceGeneration: "g-cand",
			SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			Callbacks: checkpoint.BarrierCallbacks{
				CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
					return fx.coord.CommitCheckpointRetention(cCtx, "worker-cand", cpID, blobs, gitObjs, nil)
				},
			},
		})
		testutil.FailErr(t, "NewPublisher", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{
			CheckpointID: "cp-cand",
			CandidateBases: map[layeredfs.QualifiedPath][]layeredfs.BaseCapture{
				qp: {{Kind: layeredfs.EntryRegular, SHA256: candSHA, Size: candSize}},
			},
		})
		testutil.FailErr(t, "Publish cp-cand", err)
		testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion: recovery.FormatVersion, WorkerID: "worker-cand", ViewID: view.ViewID,
			TaskID: "t-cand", ProjectID: "p-cand", AdapterID: fx.mountedAdp.ID(), LastPublishedCheckpointID: "cp-cand",
		}))

		// While cp-cand is referenced, GC must preserve its candidate base blob.
		_, err = fx.coord.CollectGarbage(ctx)
		testutil.FailErr(t, "CollectGarbage while referenced", err)
		if _, err := fx.cpStore.VerifyBlob(candSHA, candSize); err != nil {
			t.Fatalf("candidate base blob %s missing while cp-cand referenced: %v", candSHA, err)
		}

		// Once worker-cand is released, GC must collect the unreferenced candidate base blob.
		testutil.FailErr(t, "release worker-cand", releaseWorker(t, fx.coord, "worker-cand"))
		rep, err := fx.coord.CollectGarbage(ctx)
		testutil.FailErr(t, "CollectGarbage after release", err)
		if !slices.Contains(rep.CollectedBlobs, candSHA) {
			t.Fatalf("expected candidate base blob %s collected after release, got %v", candSHA, rep.CollectedBlobs)
		}
	})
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
			testutil.FailErr(t, "release", releaseWorker(t, fx.coord, "apart"))
			store, records := fx.cpStore.RootDir(), filepath.Join(fx.baseDir, "recovery")
			unreadable := path(store, records)
			testutil.FailErr(t, "drop record", os.Remove(unreadable))
			testutil.FailErr(t, "damage record", os.WriteFile(unreadable, []byte("{"), 0o600))
			before := treeContent(t, store, records)

			_, err := fx.coord.CollectGarbage(t.Context())
			if err == nil || !strings.Contains(err.Error(), "second") {
				t.Fatalf("collection error = %v, want one naming the unreadable record", err)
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

func reopenRecoveryStores(t *testing.T, fx *recoveryFixture, boot string) (*checkpoint.Store, *privategit.Manager, *recovery.Coordinator, error) {
	t.Helper()
	cpStore, err := checkpoint.NewStore(filepath.Join(fx.baseDir, "cpstore"))
	if err != nil {
		return nil, nil, nil, err
	}
	gitMgr, err := privategit.NewManager(privategit.ManagerConfig{
		BackingDir: filepath.Join(fx.baseDir, "privategit"),
	})
	if err != nil {
		return nil, nil, nil, err
	}
	coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir:         filepath.Join(fx.baseDir, "recovery"),
		CheckpointStore: cpStore,
		GitStore:        gitMgr.Store(),
		GitManager:      gitMgr,
		CurrentBootID:   boot,
		MountReconciler: recovery.ConnectionReconciler{},
	})
	return cpStore, gitMgr, coord, err
}

func assertDiskAndInventoryMatch(t *testing.T, cpStore *checkpoint.Store, coord *recovery.Coordinator, recordsDir string, wantCheckpoints map[string]bool) {
	t.Helper()
	want := sortedKeys(wantCheckpoints)
	storeDir := cpStore.RootDir()
	inv, err := coord.LoadInventory()
	testutil.FailErr(t, "load inventory", err)
	invIDs := map[string]bool{}
	for _, entry := range inv.Entries {
		if entry.CheckpointID != "" {
			invIDs[entry.CheckpointID] = true
		}
	}
	for what, listed := range map[string][]string{
		"checkpoint folders": storedNames(t, filepath.Join(storeDir, "checkpoints"), ""),
		"retention records":  storedNames(t, filepath.Join(storeDir, "retention"), ".json"),
		"landing receipts":   storedNames(t, filepath.Join(recordsDir, "landings"), ".json"),
		"inventory entries":  sortedKeys(invIDs),
	} {
		if !slices.Equal(listed, want) {
			t.Errorf("%s = %v, want %v", what, listed, want)
		}
	}
	for id := range wantCheckpoints {
		if _, err := cpStore.LoadManifest(id); err != nil {
			t.Errorf("checkpoint %s is not whole: %v", id, err)
		}
	}
}

func publishGitCommitInView(t *testing.T, fx *recoveryFixture, workerID, viewID, checkpointID string, commitRetention bool) *privategit.CheckpointGitState {
	t.Helper()
	ctx := t.Context()
	req := fx.prepareRequest(viewID)
	req.WorkerID, req.GitInterceptor = workerID, fx.gitMgr
	view, err := fx.mountedAdp.Prepare(ctx, req)
	testutil.FailErr(t, "prepare view", err)
	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // "+checkpointID+"\n"), 0o644)
	testutil.FailErr(t, "write app.go", err)
	commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, view.ViewID), "feat-"+checkpointID, "app.go")
	cpGit, err := fx.gitMgr.CaptureCheckpointGitState(ctx, view.ViewID, checkpointID)
	testutil.FailErr(t, "capture git state", err)
	if commitRetention {
		pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core: view.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task", ProjectID: "project", SourceGeneration: "gen-1",
			SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			Callbacks: checkpoint.BarrierCallbacks{
				CommitRetention: func(ctx context.Context, id string, blobs, gitObjects []string) error {
					return fx.coord.CommitCheckpointRetention(ctx, workerID, id, blobs, gitObjects, nil)
				},
			},
		})
		testutil.FailErr(t, "new publisher", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{
			CheckpointID: checkpointID,
			PrivateGit: checkpoint.PrivateGitSnapshot{
				HeadRef: cpGit.HeadSymbolic, Refs: cpGit.Refs, RetainedObjects: cpGit.Artifact.ReachableOIDs,
			},
		})
		testutil.FailErr(t, "publish", err)
		testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: view.ViewID, TaskID: "task", ProjectID: "project",
			AdapterID: fx.mountedAdp.ID(), LastPublishedCheckpointID: checkpointID,
		}))
		testutil.FailErr(t, "record landing", fx.coord.RecordCheckpointLanded(recovery.LandingReceipt{
			CheckpointID: checkpointID, WorkerID: workerID, ProjectID: "project",
		}))
	}
	_, err = fx.mountedAdp.Release(ctx, view.ViewID)
	testutil.FailErr(t, "release view", err)
	testutil.FailErr(t, "release private git view", fx.gitMgr.ReleaseView(view.ViewID))
	return cpGit
}

func TestCollectionRemovalRefusedAtEachStep(t *testing.T) {
	t.Parallel()

	t.Run("checkpoint_folder", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		for _, w := range collectedWorkers() {
			publishCollectedWorker(t, fx, w)
		}
		for _, name := range []string{"first", "second", "third"} {
			testutil.FailErr(t, "release "+name, releaseWorker(t, fx.coord, name))
		}
		storeDir := fx.cpStore.RootDir()
		recordsDir := filepath.Join(fx.baseDir, "recovery")
		lockedDir := filepath.Join(storeDir, "checkpoints", "cp-second")
		testutil.FailErr(t, "chmod cp-second read-only", os.Chmod(lockedDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		report, err := fx.coord.CollectGarbage(t.Context())
		if err == nil {
			t.Fatalf("CollectGarbage err = nil, want removal refusal error for cp-second")
		}
		if !slices.Contains(report.CollectedCheckpoints, "cp-third") {
			t.Errorf("CollectedCheckpoints = %v, want cp-third collected", report.CollectedCheckpoints)
		}
		// cp-second could not be removed, so cp-second and its parent cp-first stay whole alongside cp-apart.
		kept := map[string]bool{"cp-first": true, "cp-second": true, "cp-apart": true}
		assertDiskAndInventoryMatch(t, fx.cpStore, fx.coord, recordsDir, kept)

		testutil.FailErr(t, "restore cp-second permissions", os.Chmod(lockedDir, 0o700))
		cpStore2, _, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		assertDiskAndInventoryMatch(t, cpStore2, coord2, recordsDir, kept)

		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect after restoring permissions", err)
		assertDiskAndInventoryMatch(t, cpStore2, coord2, recordsDir, map[string]bool{"cp-apart": true})
	})

	t.Run("blob", func(t *testing.T) {
		t.Parallel()
		testBlobRemovalRefusalIsRetried(t)
	})

	t.Run("landing_receipt", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		for _, w := range collectedWorkers() {
			publishCollectedWorker(t, fx, w)
		}
		testutil.FailErr(t, "release apart", releaseWorker(t, fx.coord, "apart"))
		recordsDir := filepath.Join(fx.baseDir, "recovery")
		landingsDir := filepath.Join(recordsDir, "landings")
		testutil.FailErr(t, "chmod landings read-only", os.Chmod(landingsDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(landingsDir, 0o700) })

		if _, err := fx.coord.CollectGarbage(t.Context()); err == nil {
			t.Fatalf("CollectGarbage err = nil, want landing receipt removal refusal error")
		}
		if _, err := os.Stat(filepath.Join(landingsDir, "cp-apart.json")); err != nil {
			t.Fatalf("expected cp-apart landing receipt to remain after refusal: %v", err)
		}

		testutil.FailErr(t, "restore landings permissions", os.Chmod(landingsDir, 0o700))
		cpStore2, _, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect after restoring landings permissions", err)
		assertDiskAndInventoryMatch(t, cpStore2, coord2, recordsDir, map[string]bool{"cp-first": true, "cp-second": true, "cp-third": true})
	})

	t.Run("git_lease_release", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cpGit := publishGitCommitInView(t, fx, "w-git", "view-git-refuse", "cp-git-refuse", true)
		leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
		if leases := storedNames(t, leasesDir, ".json"); len(leases) != 1 || leases[0] != cpGit.Artifact.LeaseID {
			t.Fatalf("leases = %v, want single lease [%s]", leases, cpGit.Artifact.LeaseID)
		}

		testutil.FailErr(t, "chmod leases read-only", os.Chmod(leasesDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(leasesDir, 0o700) })
		// Releasing the worker result does not touch checkpoint leases, so nothing else is held up.
		testutil.FailErr(t, "release worker result while leases read-only", releaseWorker(t, fx.coord, "w-git"))
		if _, err := fx.coord.CollectGarbage(t.Context()); err == nil {
			t.Fatalf("CollectGarbage err = nil, want lease removal refusal error")
		}
		if got := fx.gitMgr.Store().ActiveLeases(); got != 1 {
			t.Fatalf("ActiveLeases after refused lease removal = %d, want 1", got)
		}

		testutil.FailErr(t, "restore leases permissions", os.Chmod(leasesDir, 0o700))
		cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect after restore", err)
		assertDiskAndInventoryMatch(t, cpStore2, coord2, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
		if got := gitMgr2.Store().ActiveLeases(); got != 0 {
			t.Errorf("ActiveLeases = %d, want 0", got)
		}
		if got := gitMgr2.Store().Metrics().RetainedObjects; got != 0 {
			t.Errorf("RetainedObjects = %d, want 0", got)
		}
	})

	t.Run("backing_folder_refused_keeps_git_object_and_checkpoint", func(t *testing.T) {
		t.Parallel()
		testBackingFolderRefusalKeepsGitCheckpoint(t)
	})

	t.Run("checkpoint_move_refused_keeps_git_object_and_checkpoint", func(t *testing.T) {
		t.Parallel()
		testCheckpointMoveRefusalKeepsGitCheckpoint(t)
	})
}

// testBlobRemovalRefusalIsRetried keeps the content of every kept checkpoint and
// collects the orphan once its folder can be written again.
func testBlobRemovalRefusalIsRetried(t *testing.T) {
	t.Helper()
	fx := newRecoveryFixture(t)
	for _, w := range collectedWorkers() {
		publishCollectedWorker(t, fx, w)
	}
	apartManifest, err := fx.cpStore.LoadManifest("cp-apart")
	testutil.FailErr(t, "load cp-apart manifest", err)
	var apartOnlySHA string
	for _, e := range apartManifest.Entries {
		if e.Final.SHA256 != "" {
			apartOnlySHA = e.Final.SHA256
			break
		}
	}
	if apartOnlySHA == "" {
		t.Fatal("expected cp-apart to reference a blob")
	}
	firstManifest, err := fx.cpStore.LoadManifest("cp-first")
	testutil.FailErr(t, "load cp-first manifest", err)
	firstEntry := firstManifest.Entries[0]
	wantFirstBytes, err := fx.cpStore.ReadEntryContent("cp-first", firstEntry.Path)
	testutil.FailErr(t, "read cp-first entry before GC", err)

	testutil.FailErr(t, "release apart", releaseWorker(t, fx.coord, "apart"))
	blobsDir := filepath.Join(fx.cpStore.RootDir(), "blobs")
	recordsDir := filepath.Join(fx.baseDir, "recovery")
	testutil.FailErr(t, "chmod blobs read-only", os.Chmod(blobsDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(blobsDir, 0o700) })

	if _, err := fx.coord.CollectGarbage(t.Context()); err == nil {
		t.Fatalf("CollectGarbage err = nil, want blob removal refusal error")
	}
	kept := map[string]bool{"cp-first": true, "cp-second": true, "cp-third": true}
	assertDiskAndInventoryMatch(t, fx.cpStore, fx.coord, recordsDir, kept)

	testutil.FailErr(t, "restore blobs permissions", os.Chmod(blobsDir, 0o700))
	cpStore2, _, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
	testutil.FailErr(t, "reopen stores", err)
	rep, err := coord2.CollectGarbage(t.Context())
	testutil.FailErr(t, "collect after restoring blobs permissions", err)
	assertDiskAndInventoryMatch(t, cpStore2, coord2, recordsDir, kept)
	if !slices.Contains(rep.CollectedBlobs, apartOnlySHA) {
		t.Fatalf("expected orphan blob %s collected on retry, got %v", apartOnlySHA, rep.CollectedBlobs)
	}
	if _, err := os.Stat(filepath.Join(blobsDir, apartOnlySHA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected orphan blob file %s removed on disk, got err=%v", apartOnlySHA, err)
	}
	gotFirstBytes, err := cpStore2.ReadEntryContent("cp-first", firstEntry.Path)
	testutil.FailErr(t, "read cp-first entry after retry GC", err)
	if !bytes.Equal(gotFirstBytes, wantFirstBytes) {
		t.Fatalf("cp-first content after retry GC = %q, want %q", string(gotFirstBytes), string(wantFirstBytes))
	}
}

func testBackingFolderRefusalKeepsGitCheckpoint(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	fx := newRecoveryFixture(t)
	cpGit := publishGitCommitInView(t, fx, "w-git-backing", "view-git-backing", "cp-git-backing", true)
	// Reopen the published bytes in a new view with no private Git activity.
	const view = "restored"
	backingDir := fx.prepareRequest(view).BackingDir
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: view, BackingDir: backingDir,
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "prepare restored view", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // cp-git-backing\n"), 0o644)
	testutil.FailErr(t, "restore published bytes", err)
	testutil.FailErr(t, "disconnect restored view", core.ReleaseView())
	j, err := fx.coord.LoadWorkerJournal("w-git-backing")
	testutil.FailErr(t, "load journal", err)
	j.ViewID, j.BackingDir = view, backingDir
	testutil.FailErr(t, "save journal with backing dir", fx.coord.SaveWorkerJournal(j))

	testutil.FailErr(t, "chmod backing read-only", os.Chmod(backingDir, 0o500))
	staged := filepath.Join(filepath.Dir(backingDir), "removing", filepath.Base(backingDir))
	t.Cleanup(func() {
		_ = os.Chmod(staged, 0o700)
		_ = os.Chmod(backingDir, 0o700)
	})
	if err := releaseWorker(t, fx.coord, "w-git-backing"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("release = %v, want backing removal refused", err)
	}
	_, err = fx.coord.CollectGarbage(ctx)
	testutil.FailErr(t, "collect while backing removal refused", err)

	cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
	testutil.FailErr(t, "reopen stores", err)
	if _, err := coord2.VerifyCheckpointReconstructible(ctx, "cp-git-backing"); err != nil {
		t.Fatalf("VerifyCheckpointReconstructible after backing refusal: %v", err)
	}
	for _, oid := range cpGit.Artifact.ReachableOIDs {
		if !gitMgr2.Store().HasObject(oid) {
			t.Fatalf("expected git object %s retained while checkpoint lives", oid)
		}
	}

	// A read-only directory may refuse the rename itself.
	if _, err := os.Lstat(staged); errors.Is(err, os.ErrNotExist) {
		testutil.FailErr(t, "restore live permissions", os.Chmod(backingDir, 0o700))
	} else {
		testutil.FailErr(t, "restore removal permissions", os.Chmod(staged, 0o700))
	}
	testutil.FailErr(t, "release after restore", releaseWorker(t, coord2, "w-git-backing"))
	_, err = coord2.CollectGarbage(ctx)
	testutil.FailErr(t, "collect after restore", err)
	assertDiskAndInventoryMatch(t, cpStore2, coord2, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
	if got := gitMgr2.Store().ActiveLeases(); got != 0 {
		t.Errorf("ActiveLeases = %d, want 0", got)
	}
	if got := gitMgr2.Store().Metrics().RetainedObjects; got != 0 {
		t.Errorf("RetainedObjects = %d, want 0", got)
	}
}

func testCheckpointMoveRefusalKeepsGitCheckpoint(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	fx := newRecoveryFixture(t)
	cpGit := publishGitCommitInView(t, fx, "w-git-move", "view-git-move", "cp-git-move", true)
	testutil.FailErr(t, "release worker result", releaseWorker(t, fx.coord, "w-git-move"))

	checkpointsDir := filepath.Join(fx.cpStore.RootDir(), "checkpoints")
	testutil.FailErr(t, "chmod checkpoints read-only", os.Chmod(checkpointsDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(checkpointsDir, 0o700) })
	if _, err := fx.coord.CollectGarbage(ctx); err == nil {
		t.Fatal("CollectGarbage err = nil, want checkpoint move refusal error")
	}

	cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
	testutil.FailErr(t, "reopen stores", err)
	if _, err := coord2.VerifyCheckpointReconstructible(ctx, "cp-git-move"); err != nil {
		t.Fatalf("VerifyCheckpointReconstructible after move refusal: %v", err)
	}
	for _, oid := range cpGit.Artifact.ReachableOIDs {
		if !gitMgr2.Store().HasObject(oid) {
			t.Fatalf("expected git object %s retained while checkpoint lives", oid)
		}
	}

	testutil.FailErr(t, "restore checkpoints permissions", os.Chmod(checkpointsDir, 0o700))
	_, err = coord2.CollectGarbage(ctx)
	testutil.FailErr(t, "collect after restore", err)
	assertDiskAndInventoryMatch(t, cpStore2, coord2, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
	if got := gitMgr2.Store().ActiveLeases(); got != 0 {
		t.Errorf("ActiveLeases = %d, want 0", got)
	}
	if got := gitMgr2.Store().Metrics().RetainedObjects; got != 0 {
		t.Errorf("RetainedObjects = %d, want 0", got)
	}
}

func TestCollectionUnreferencedChildManifestUnreadable(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)
	for _, w := range collectedWorkers() {
		publishCollectedWorker(t, fx, w)
	}
	for _, name := range []string{"first", "second", "third"} {
		testutil.FailErr(t, "release "+name, releaseWorker(t, fx.coord, name))
	}
	storeDir := fx.cpStore.RootDir()
	recordsDir := filepath.Join(fx.baseDir, "recovery")
	badManifest := filepath.Join(storeDir, "checkpoints", "cp-second", "manifest.json")
	testutil.FailErr(t, "drop manifest", os.Remove(badManifest))
	testutil.FailErr(t, "corrupt manifest", os.WriteFile(badManifest, []byte("{"), 0o600))
	before := treeContent(t, storeDir, recordsDir)

	_, err := fx.coord.CollectGarbage(t.Context())
	if err == nil || !strings.Contains(err.Error(), "cp-second") {
		t.Fatalf("CollectGarbage err = %v, want error naming cp-second", err)
	}
	after := treeContent(t, storeDir, recordsDir)
	for file, content := range before {
		if after[file] != content {
			t.Errorf("collection modified %s while unreferenced child manifest was unreadable", file)
		}
	}
}

func TestCheckpointGitLeaseSingleAndReconciledOnReopen(t *testing.T) {
	t.Parallel()

	t.Run("single_lease_across_capture_and_claim", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cpGit := publishGitCommitInView(t, fx, "w-single", "view-single", "cp-single", true)
		leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
		leases := storedNames(t, leasesDir, ".json")
		if len(leases) != 1 || leases[0] != cpGit.Artifact.LeaseID {
			t.Fatalf("leases = %v, want single lease [%s]", leases, cpGit.Artifact.LeaseID)
		}
		claims, err := fx.coord.ListClaims()
		testutil.FailErr(t, "list claims", err)
		if len(claims) != 1 || claims[0].Kind != recovery.ClaimCheckpoint || claims[0].HolderID != "cp-single" {
			t.Fatalf("claims = %+v, want checkpoint claim for cp-single", claims)
		}

		testutil.FailErr(t, "release worker", releaseWorker(t, fx.coord, "w-single"))
		if got := fx.gitMgr.Store().ActiveLeases(); got != 1 {
			t.Fatalf("ActiveLeases after release before checkpoint removal = %d, want 1", got)
		}
		_, err = fx.coord.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect", err)
		if got := fx.gitMgr.Store().ActiveLeases(); got != 0 {
			t.Fatalf("ActiveLeases after collect = %d, want 0", got)
		}
		if got := fx.gitMgr.Store().Metrics().RetainedObjects; got != 0 {
			t.Errorf("RetainedObjects after collect = %d, want 0", got)
		}
		assertDiskAndInventoryMatch(t, fx.cpStore, fx.coord, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
	})

	t.Run("stop_between_capture_and_claim_reconciled_on_reopen", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cpGit := publishGitCommitInView(t, fx, "w-stop", "view-stop", "cp-abandoned", false)
		if got := fx.gitMgr.Store().ActiveLeases(); got != 1 {
			t.Fatalf("ActiveLeases before reopen = %d, want 1 (%s)", got, cpGit.Artifact.LeaseID)
		}
		if got := fx.gitMgr.Store().Metrics().RetainedObjects; got == 0 {
			t.Fatalf("expected retained git objects before reopen")
		}

		cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		if got := gitMgr2.Store().ActiveLeases(); got != 0 {
			t.Fatalf("ActiveLeases after reopen = %d, want 0", got)
		}
		if leases := storedNames(t, filepath.Join(gitMgr2.Store().RootDir(), "leases"), ".json"); len(leases) != 0 {
			t.Fatalf("persisted leases after reopen = %v, want empty", leases)
		}
		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect after reopen", err)
		if got := gitMgr2.Store().Metrics().RetainedObjects; got != 0 {
			t.Errorf("RetainedObjects after collect = %d, want 0", got)
		}
		assertDiskAndInventoryMatch(t, cpStore2, coord2, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
	})

	t.Run("preexisting_leaked_lease_cleared_while_live_kept", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cpGit := publishGitCommitInView(t, fx, "w-live", "view-live", "cp-live", true)
		leakedID, err := fx.gitMgr.Store().RetainForCheckpoint("cp-already-gone", cpGit.Artifact.ReachableOIDs)
		testutil.FailErr(t, "create leaked lease", err)
		// Simulate a pre-existing duplicate checkpoint lease for the live checkpoint.
		leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
		dupLease := filepath.Join(leasesDir, "lease-checkpoint-000099.json")
		dupRaw := fmt.Sprintf(`{"format_version":1,"id":"lease-checkpoint-000099","kind":"checkpoint","holder":"cp-live","oids":[%q]}`, cpGit.Artifact.ReachableOIDs[0])
		testutil.FailErr(t, "write duplicate live lease", os.WriteFile(dupLease, []byte(dupRaw), 0o600))

		cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		leases := storedNames(t, filepath.Join(gitMgr2.Store().RootDir(), "leases"), ".json")
		if !slices.Equal(leases, []string{cpGit.Artifact.LeaseID}) {
			t.Fatalf("leases after reopen = %v, want only live lease [%s] (leaked %s and duplicate lease-checkpoint-000099 removed)", leases, cpGit.Artifact.LeaseID, leakedID)
		}
		assertDiskAndInventoryMatch(t, cpStore2, coord2, filepath.Join(fx.baseDir, "recovery"), map[string]bool{"cp-live": true})
	})

	t.Run("empty_git_capture_creates_no_lease", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		emptyTrunk := filepath.Join(fx.baseDir, "empty-trunk")
		testutil.FailErr(t, "mkdir empty trunk", os.MkdirAll(emptyTrunk, 0o755))
		gittest.Init(t, emptyTrunk)
		view, err := fx.mountedAdp.Prepare(ctx, adapter.PrepareRequest{
			ViewID:         "view-empty-git",
			WorkerID:       "w-empty",
			GitInterceptor: fx.gitMgr,
			BackingDir:     filepath.Join(fx.baseDir, "backing-view-empty-git"),
			RuntimeDir:     filepath.Join(fx.baseDir, "runtime"),
			Grants: []adapter.RootGrant{
				{RootID: "primary", Label: "primary", SourcePath: emptyTrunk, IsPrimary: true},
			},
		})
		testutil.FailErr(t, "prepare view", err)
		_, err = privategit.NewGitExecutor(fx.gitMgr, view.ViewID).Run(ctx, ".", "status")
		testutil.FailErr(t, "git status to initialize unborn repo", err)
		cpGit, err := fx.gitMgr.CaptureCheckpointGitState(ctx, view.ViewID, "cp-empty-git")
		testutil.FailErr(t, "capture empty git state", err)
		_, err = fx.mountedAdp.Release(ctx, view.ViewID)
		testutil.FailErr(t, "release view", err)
		testutil.FailErr(t, "release private git view", fx.gitMgr.ReleaseView(view.ViewID))
		if len(cpGit.Artifact.ReachableOIDs) != 0 {
			t.Fatalf("ReachableOIDs = %v, want empty when no objects exist", cpGit.Artifact.ReachableOIDs)
		}
		if cpGit.Artifact.LeaseID != "" {
			t.Fatalf("LeaseID = %q, want empty when no objects exist", cpGit.Artifact.LeaseID)
		}
		if got := fx.gitMgr.Store().ActiveLeases(); got != 0 {
			t.Fatalf("ActiveLeases = %d, want 0", got)
		}
	})

	t.Run("unreadable_lease_refuses_reconcile_and_keeps_all_leases", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cpGit := publishGitCommitInView(t, fx, "w-unreadable", "view-unreadable", "cp-unreadable", false)
		leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
		badLease := filepath.Join(leasesDir, "lease-checkpoint-999999.json")
		testutil.FailErr(t, "write corrupt lease", os.WriteFile(badLease, []byte("{"), 0o600))

		if err := fx.gitMgr.Store().ReleaseOrphanedCheckpointLeases(func(_ string) (bool, error) {
			return false, nil
		}); !errors.Is(err, privategit.ErrCorruptObjectStore) {
			t.Fatalf("ReleaseOrphanedCheckpointLeases err = %v, want ErrCorruptObjectStore", err)
		}
		// Startup succeeds despite the unreadable lease, while preserving all leases and refusing GC.
		_, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores with unreadable lease", err)
		if _, gcErr := coord2.CollectGarbage(t.Context()); !errors.Is(gcErr, privategit.ErrCorruptObjectStore) {
			t.Fatalf("CollectGarbage err = %v, want ErrCorruptObjectStore while lease is unreadable", gcErr)
		}
		leases := storedNames(t, leasesDir, ".json")
		if !slices.Contains(leases, cpGit.Artifact.LeaseID) || !slices.Contains(leases, "lease-checkpoint-999999") {
			t.Fatalf("leases after unreadable-lease startup = %v, want both leases preserved", leases)
		}
		if got := gitMgr2.Store().Metrics().RetainedObjects; got == 0 {
			t.Fatalf("expected git objects retained while lease is unreadable")
		}
	})
}

func TestReleaseWorkerResultKeepsJournalWhenBackingDirRemovalFails(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)
	backingDir := filepath.Join(fx.baseDir, "backing-w-refused")
	disconnectedStorage(t, backingDir)
	nestedDir := filepath.Join(backingDir, "nested")
	testutil.FailErr(t, "mkdir nested backing", os.MkdirAll(nestedDir, 0o755))
	testutil.FailErr(t, "write nested file", os.WriteFile(filepath.Join(nestedDir, "keep.txt"), []byte("keep"), 0o644))
	testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion,
		WorkerID:      "w-backing-refused",
		ViewID:        "view-backing-refused",
		TaskID:        "task-backing-refused",
		ProjectID:     "project",
		AdapterID:     fx.mountedAdp.ID(),
		BackingDir:    backingDir,
	}))

	// Refusal after the rename must preserve custody of the remainder.
	staged := filepath.Join(filepath.Dir(backingDir), "removing", filepath.Base(backingDir))
	testutil.FailErr(t, "chmod nestedDir 0555", os.Chmod(nestedDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(nestedDir, 0o755) })

	if err := releaseWorker(t, fx.coord, "w-backing-refused"); err == nil {
		t.Fatal("expected ReleaseWorkerResult to fail when BackingDir cannot be removed")
	}
	if _, err := fx.coord.LoadWorkerJournal("w-backing-refused"); err != nil {
		t.Fatalf("journal should remain after failed BackingDir removal, got err=%v", err)
	}

	if _, err := os.Lstat(backingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal left live storage: %v", err)
	}
	nestedDir = filepath.Join(staged, "nested")
	if data, err := os.ReadFile(filepath.Join(nestedDir, "keep.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("staged remainder %q: %v", data, err)
	}
	// Model interruption after the rest of the evidence has gone.
	for _, name := range []string{"working", "journal", "bases"} {
		testutil.FailErr(t, "interrupt cleanup", os.RemoveAll(filepath.Join(staged, name)))
	}
	testutil.FailErr(t, "restore nestedDir 0755", os.Chmod(nestedDir, 0o755))
	testutil.FailErr(t, "second ReleaseWorkerResult", releaseWorker(t, fx.coord, "w-backing-refused"))
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged storage after second release err = %v, want os.ErrNotExist", err)
	}
	if _, err := fx.coord.LoadWorkerJournal("w-backing-refused"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after second release err = %v, want os.ErrNotExist", err)
	}
}

func TestOldClaimReleaseDoesNotDropNewCheckpointsReusedLease(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	t.Run("checkpoint_claim_with_reused_lease_number", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cp1 := publishGitCommitInView(t, fx, "w-old", "view-old", "cp-old", true)
		oldLeaseID := cp1.Artifact.LeaseID
		if oldLeaseID == "" {
			t.Fatal("expected cp-old lease")
		}

		// A stored claim may still name a lease after its checkpoint is gone.
		oldClaim := func(coord *recovery.Coordinator) recovery.RetentionClaim {
			t.Helper()
			claims, err := coord.ListClaims()
			testutil.FailErr(t, "read checkpoint claims", err)
			for _, claim := range claims {
				if claim.Kind == recovery.ClaimCheckpoint && claim.HolderID == "cp-old" {
					return claim
				}
			}
			t.Fatal("missing old checkpoint claim")
			return recovery.RetentionClaim{}
		}
		claim := oldClaim(fx.coord)
		claim.GitLeaseID = oldLeaseID
		testutil.FailErr(t, "store claim with old lease", fx.coord.AcquireClaim(claim))
		testutil.FailErr(t, "remove old checkpoint", fx.cpStore.RemoveCheckpoint("cp-old"))
		testutil.FailErr(t, "release old lease", fx.gitMgr.Store().ReleaseLease(oldLeaseID))
		if got := fx.gitMgr.Store().ActiveLeases(); got != 0 {
			t.Fatalf("old lease should be gone before reopen, got ActiveLeases=%d", got)
		}

		// Reopening allocates lease numbers from the files still present.
		cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-reopen")
		testutil.FailErr(t, "reopen stores", err)
		fx2 := &recoveryFixture{
			baseDir:    fx.baseDir,
			trunkDir:   fx.trunkDir,
			cpStore:    cpStore2,
			gitMgr:     gitMgr2,
			coord:      coord2,
			mountedAdp: fx.mountedAdp,
		}
		cp2 := publishGitCommitInView(t, fx2, "w-new", "view-new", "cp-new", true)
		if cp2.Artifact.LeaseID != oldLeaseID {
			t.Fatalf("new checkpoint lease = %q, want reused %q to exercise collision", cp2.Artifact.LeaseID, oldLeaseID)
		}

		if got := oldClaim(coord2).GitLeaseID; got != oldLeaseID {
			t.Fatalf("stored claim names %q, want reused lease %q", got, oldLeaseID)
		}
		testutil.FailErr(t, "release old claim", coord2.ReleaseClaim(claim.ClaimID))
		leases := storedNames(t, filepath.Join(gitMgr2.Store().RootDir(), "leases"), ".json")
		if !slices.Equal(leases, []string{cp2.Artifact.LeaseID}) {
			t.Fatalf("leases after old claim release = %v, want [%s] kept for cp-new", leases, cp2.Artifact.LeaseID)
		}

		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect garbage", err)
		for _, oid := range cp2.Artifact.ReachableOIDs {
			if !gitMgr2.Store().HasObject(oid) {
				t.Errorf("cp-new git object %s was deleted after releasing old claim", oid)
			}
		}
	})

	t.Run("stacked_child_claim_with_reused_lease_number", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cp1 := publishGitCommitInView(t, fx, "w-parent", "view-parent", "cp-parent", true)
		oldStackedLease, err := fx.gitMgr.Store().RetainForStackedChild("w-child-old", "cp-parent", cp1.Artifact.ReachableOIDs)
		testutil.FailErr(t, "retain old stacked child", err)
		testutil.FailErr(t, "acquire old stacked claim", fx.coord.AcquireClaim(recovery.RetentionClaim{
			ClaimID:       "claim-stacked-w-child-old-cp-parent",
			Kind:          recovery.ClaimStackedChild,
			HolderID:      "w-child-old",
			WorkerID:      "w-child-old",
			CheckpointIDs: []string{"cp-parent"},
			GitObjects:    cp1.Artifact.ReachableOIDs,
			GitLeaseID:    oldStackedLease,
		}))

		retentionDir := filepath.Join(fx.baseDir, "recovery", "retention")
		testutil.FailErr(t, "chmod retention 0555", os.Chmod(retentionDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(retentionDir, 0o755) })
		if err := fx.coord.ReleaseClaim("claim-stacked-w-child-old-cp-parent"); err == nil {
			t.Fatal("expected stacked ReleaseClaim to fail when retention dir is read-only")
		}
		testutil.FailErr(t, "restore retention 0755", os.Chmod(retentionDir, 0o755))

		_, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-stacked")
		testutil.FailErr(t, "reopen stores", err)
		newStackedLease, err := gitMgr2.Store().RetainForStackedChild("w-child-new", "cp-parent", cp1.Artifact.ReachableOIDs)
		testutil.FailErr(t, "retain new stacked child", err)
		if newStackedLease != oldStackedLease {
			t.Fatalf("new stacked lease = %q, want reused %q", newStackedLease, oldStackedLease)
		}

		testutil.FailErr(t, "release old stacked claim", coord2.ReleaseClaim("claim-stacked-w-child-old-cp-parent"))
		leases := storedNames(t, filepath.Join(gitMgr2.Store().RootDir(), "leases"), ".json")
		if !slices.Contains(leases, newStackedLease) {
			t.Fatalf("leases = %v, want new stacked lease %s preserved", leases, newStackedLease)
		}
	})

	t.Run("unreadable_leases_dir_fails_closed_and_reloads_after_repair", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		cp := publishGitCommitInView(t, fx, "w-unreadable-rel", "view-unreadable-rel", "cp-unreadable-rel", true)
		if cp.Artifact.LeaseID == "" {
			t.Fatal("expected checkpoint lease")
		}
		stackedLease, err := fx.gitMgr.Store().RetainForStackedChild("w-child-unreadable", "cp-unreadable-rel", cp.Artifact.ReachableOIDs)
		testutil.FailErr(t, "retain stacked child", err)
		testutil.FailErr(t, "acquire stacked claim", fx.coord.AcquireClaim(recovery.RetentionClaim{
			ClaimID:       "claim-stacked-w-child-unreadable-cp-unreadable-rel",
			Kind:          recovery.ClaimStackedChild,
			HolderID:      "w-child-unreadable",
			WorkerID:      "w-child-unreadable",
			CheckpointIDs: []string{"cp-unreadable-rel"},
			GitObjects:    cp.Artifact.ReachableOIDs,
			GitLeaseID:    stackedLease,
		}))
		leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
		testutil.FailErr(t, "chmod leases 0000", os.Chmod(leasesDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(leasesDir, 0o700) })

		// Reopen while leases/ is unreadable: startup is non-fatal, so in-memory leases map is empty.
		_, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-unreadable-leases")
		testutil.FailErr(t, "reopen with unreadable leases dir", err)

		// ReleaseClaim on the stacked-child claim must fail closed and keep the claim while leases/ cannot be read.
		if err := coord2.ReleaseClaim("claim-stacked-w-child-unreadable-cp-unreadable-rel"); err == nil {
			t.Fatal("expected ReleaseClaim to fail closed while leases/ is unreadable")
		}
		// ReleaseWorkerResult on the checkpoint succeeds (does not touch leases), and CollectGarbage fails closed on leases/.
		testutil.FailErr(t, "release worker result", releaseWorker(t, coord2, "w-unreadable-rel"))
		if _, err := coord2.CollectGarbage(t.Context()); err == nil {
			t.Fatal("expected CollectGarbage to fail closed while leases/ is unreadable")
		}

		// Repair permissions without restarting: ReleaseClaim and CollectGarbage reload from disk and drop all leases.
		testutil.FailErr(t, "restore leases 0700", os.Chmod(leasesDir, 0o700))
		testutil.FailErr(t, "ReleaseClaim after repair", coord2.ReleaseClaim("claim-stacked-w-child-unreadable-cp-unreadable-rel"))
		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "CollectGarbage after repair", err)
		if got := storedNames(t, leasesDir, ".json"); len(got) != 0 {
			t.Fatalf("leases after repaired cleanup = %v, want empty", got)
		}
		if got := gitMgr2.Store().ActiveLeases(); got != 0 {
			t.Fatalf("ActiveLeases after repaired cleanup = %d, want 0", got)
		}
		claims, err := coord2.ListClaims()
		testutil.FailErr(t, "list claims after repaired cleanup", err)
		if len(claims) != 0 {
			t.Fatalf("claims after repaired cleanup = %+v, want empty", claims)
		}
	})
}

func TestRemoveCheckpointStopsAfterEachStepAndNextCleanupFinishes(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	steps := []string{"after_rename", "after_latest", "after_record", "during_delete", "refused_rename"}
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			fx := newRecoveryFixture(t)
			cpID := "cp-" + step
			publishCollectedWorker(t, fx, collectedWorker{name: step, files: map[string]string{step + ".txt": "payload-" + step}})
			testutil.FailErr(t, "release worker claim", releaseWorker(t, fx.coord, step))

			cpDir := filepath.Join(fx.cpStore.RootDir(), "checkpoints", cpID)
			removingDir := filepath.Join(fx.cpStore.RootDir(), "removing")
			stagedDir := filepath.Join(removingDir, cpID)
			latestPath := filepath.Join(fx.cpStore.RootDir(), "latest")
			retentionPath := filepath.Join(fx.cpStore.RootDir(), "retention", cpID+".json")

			switch step {
			case "refused_rename":
				// Block atomic rename out of live checkpoints/.
				testutil.FailErr(t, "chmod removing 0555", os.Chmod(removingDir, 0o555))
				t.Cleanup(func() { _ = os.Chmod(removingDir, 0o755) })
				report, err := fx.coord.CollectGarbage(t.Context())
				if err == nil {
					t.Fatal("expected CollectGarbage error when rename into removing/ is refused")
				}
				if !slices.Contains(report.RetainedCheckpoints, cpID) {
					t.Fatalf("RetainedCheckpoints = %v, want %s kept whole when rename failed", report.RetainedCheckpoints, cpID)
				}
				m, mErr := fx.cpStore.ReadManifest(cpID)
				if mErr != nil {
					t.Fatalf("kept checkpoint manifest broken after refused rename: %v", mErr)
				}
				if len(m.Entries) == 0 {
					t.Fatalf("kept checkpoint manifest has no entries")
				}
				for _, entry := range m.Entries {
					if entry.Final.SHA256 != "" {
						raw, bErr := fx.cpStore.ReadBlob(entry.Final.SHA256)
						if bErr != nil || string(raw) != "payload-"+step {
							t.Fatalf("kept checkpoint blob %s unreadable after refused rename: raw=%q err=%v", entry.Final.SHA256, string(raw), bErr)
						}
					}
				}
				if gotLatest, lErr := fx.cpStore.LatestCheckpointID(); lErr != nil || gotLatest != cpID {
					t.Fatalf("latest after refused rename = (%q, %v), want %q", gotLatest, lErr, cpID)
				}
				testutil.FailErr(t, "restore removing 0755", os.Chmod(removingDir, 0o755))

			case "after_rename":
				// Simulate stopping right after Step 1 (rename to removing/), before latest/record/delete.
				testutil.FailErr(t, "stage rename", os.Rename(cpDir, stagedDir))

			case "after_latest":
				// Simulate stopping after Step 2 (latest removed), before retention record & delete.
				testutil.FailErr(t, "stage rename", os.Rename(cpDir, stagedDir))
				testutil.FailErr(t, "remove latest", os.Remove(latestPath))

			case "after_record":
				// Simulate stopping after Step 3 (retention record removed), before delete.
				testutil.FailErr(t, "stage rename", os.Rename(cpDir, stagedDir))
				testutil.FailErr(t, "remove latest", os.Remove(latestPath))
				testutil.FailErr(t, "remove retention", os.Remove(retentionPath))

			case "during_delete":
				// Simulate stopping mid-Step 4 (manifest inside removing/<id> deleted, folder still present).
				testutil.FailErr(t, "stage rename", os.Rename(cpDir, stagedDir))
				testutil.FailErr(t, "remove latest", os.Remove(latestPath))
				testutil.FailErr(t, "remove retention", os.Remove(retentionPath))
				testutil.FailErr(t, "partial delete inside removing", os.Remove(filepath.Join(stagedDir, "manifest.json")))
			}

			// Next cleanup finishes everything cleanly, latest included.
			_, err := fx.coord.CollectGarbage(t.Context())
			testutil.FailErr(t, "next CollectGarbage", err)

			for _, gone := range []string{cpDir, stagedDir, latestPath, retentionPath} {
				if _, sErr := os.Stat(gone); !errors.Is(sErr, os.ErrNotExist) {
					t.Errorf("%s still present after next cleanup: err=%v", gone, sErr)
				}
			}
			assertDiskAndInventoryMatch(t, fx.cpStore, fx.coord, filepath.Join(fx.baseDir, "recovery"), map[string]bool{})
		})
	}
}
