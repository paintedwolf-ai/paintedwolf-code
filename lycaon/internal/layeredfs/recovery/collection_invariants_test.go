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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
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
	view, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest(viewID))
	testutil.FailErr(t, "prepare view", err)
	testutil.FailErr(t, "bind private git", fx.mountedAdp.BindPrivateGit(view.ViewID, workerID, fx.gitMgr))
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
			testutil.FailErr(t, "release "+name, fx.coord.ReleaseWorkerResult(name))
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
		fx := newRecoveryFixture(t)
		for _, w := range collectedWorkers() {
			publishCollectedWorker(t, fx, w)
		}
		testutil.FailErr(t, "release apart", fx.coord.ReleaseWorkerResult("apart"))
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
		_, err = coord2.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect after restoring blobs permissions", err)
		assertDiskAndInventoryMatch(t, cpStore2, coord2, recordsDir, kept)
	})

	t.Run("landing_receipt", func(t *testing.T) {
		t.Parallel()
		fx := newRecoveryFixture(t)
		for _, w := range collectedWorkers() {
			publishCollectedWorker(t, fx, w)
		}
		testutil.FailErr(t, "release apart", fx.coord.ReleaseWorkerResult("apart"))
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
		if err := fx.coord.ReleaseWorkerResult("w-git"); err == nil {
			t.Fatalf("ReleaseWorkerResult err = nil, want lease removal refusal error")
		}
		claims, err := fx.coord.ListClaims()
		testutil.FailErr(t, "list claims after refused release", err)
		if len(claims) != 1 || claims[0].ClaimID != "claim-cp-cp-git-refuse" {
			t.Fatalf("claims = %+v, want claim retained when lease release fails", claims)
		}
		if _, err := fx.coord.LoadWorkerJournal("w-git"); err != nil {
			t.Fatalf("expected worker journal to stay while claim release failed: %v", err)
		}

		testutil.FailErr(t, "restore leases permissions", os.Chmod(leasesDir, 0o700))
		cpStore2, gitMgr2, coord2, err := reopenRecoveryStores(t, fx, "boot-2")
		testutil.FailErr(t, "reopen stores", err)
		testutil.FailErr(t, "second release worker result after restore", coord2.ReleaseWorkerResult("w-git"))
		if remainingClaims, err := coord2.ListClaims(); err != nil || len(remainingClaims) != 0 {
			t.Fatalf("claims after second ReleaseWorkerResult = %+v (err=%v), want empty", remainingClaims, err)
		}
		if _, err := coord2.LoadWorkerJournal("w-git"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("journal after second ReleaseWorkerResult err = %v, want fs.ErrNotExist", err)
		}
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
}

func TestCollectionUnreferencedChildManifestUnreadable(t *testing.T) {
	t.Parallel()
	fx := newRecoveryFixture(t)
	for _, w := range collectedWorkers() {
		publishCollectedWorker(t, fx, w)
	}
	for _, name := range []string{"first", "second", "third"} {
		testutil.FailErr(t, "release "+name, fx.coord.ReleaseWorkerResult(name))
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
		if len(claims) != 1 || claims[0].GitLeaseID != cpGit.Artifact.LeaseID {
			t.Fatalf("claims = %+v, want claim owning %s", claims, cpGit.Artifact.LeaseID)
		}

		testutil.FailErr(t, "release worker", fx.coord.ReleaseWorkerResult("w-single"))
		if got := fx.gitMgr.Store().ActiveLeases(); got != 0 {
			t.Fatalf("ActiveLeases after release = %d, want 0", got)
		}
		_, err = fx.coord.CollectGarbage(t.Context())
		testutil.FailErr(t, "collect", err)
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
			ViewID:     "view-empty-git",
			BackingDir: filepath.Join(fx.baseDir, "backing-view-empty-git"),
			RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
			Grants: []adapter.RootGrant{
				{RootID: "primary", Label: "primary", SourcePath: emptyTrunk, IsPrimary: true},
			},
		})
		testutil.FailErr(t, "prepare view", err)
		testutil.FailErr(t, "bind private git", fx.mountedAdp.BindPrivateGit(view.ViewID, "w-empty", fx.gitMgr))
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

		if err := fx.gitMgr.Store().ReleaseOrphanedCheckpointLeases(func(_, _ string) (bool, error) {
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

	// Lock nestedDir so os.RemoveAll(backingDir) fails on the first release.
	testutil.FailErr(t, "chmod nestedDir 0555", os.Chmod(nestedDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(nestedDir, 0o755) })

	if err := fx.coord.ReleaseWorkerResult("w-backing-refused"); err == nil {
		t.Fatal("expected ReleaseWorkerResult to fail when BackingDir cannot be removed")
	}
	if _, err := fx.coord.LoadWorkerJournal("w-backing-refused"); err != nil {
		t.Fatalf("journal should remain after failed BackingDir removal, got err=%v", err)
	}

	// Restore permissions; the second release removes both BackingDir and the journal.
	testutil.FailErr(t, "restore nestedDir 0755", os.Chmod(nestedDir, 0o755))
	testutil.FailErr(t, "second ReleaseWorkerResult", fx.coord.ReleaseWorkerResult("w-backing-refused"))
	if _, err := os.Stat(backingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("BackingDir stat after second release err = %v, want os.ErrNotExist", err)
	}
	if _, err := fx.coord.LoadWorkerJournal("w-backing-refused"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after second release err = %v, want os.ErrNotExist", err)
	}
}
