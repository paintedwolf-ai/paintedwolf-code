package recovery_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestMain(m *testing.M) {
	if runtime.GOMAXPROCS(0) < 2 {
		runtime.GOMAXPROCS(2)
	}
	gittestsetup.Enable()
	os.Exit(m.Run())
}

type recoveryFixture struct {
	t          *testing.T
	baseDir    string
	trunkDir   string
	cpStore    *checkpoint.Store
	gitMgr     *privategit.Manager
	coord      *recovery.Coordinator
	mountedAdp *adaptertest.Mounted
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	baseDir := t.TempDir()
	trunkDir := filepath.Join(baseDir, "trunk")
	if err := os.MkdirAll(filepath.Join(trunkDir, "sub"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	gittest.Init(t, trunkDir)
	writeFile(t, filepath.Join(trunkDir, "app.go"), "package main // v0\n")
	writeFile(t, filepath.Join(trunkDir, "keep.txt"), "keep-v0\n")
	writeFile(t, filepath.Join(trunkDir, "sub", "dir.txt"), "dir-v0\n")
	gittest.CommitAll(t, trunkDir, "initial trunk")

	cpStore, err := checkpoint.NewStore(filepath.Join(baseDir, "cpstore"))
	testutil.FailErr(t, "checkpoint.NewStore failed", err)
	gitMgr, err := privategit.NewManager(privategit.ManagerConfig{
		BackingDir: filepath.Join(baseDir, "privategit"),
	})
	testutil.FailErr(t, "privategit.NewManager failed", err)

	fx := &recoveryFixture{t: t, baseDir: baseDir, trunkDir: trunkDir, cpStore: cpStore, gitMgr: gitMgr}
	fx.coord = fx.coordinatorOnBoot("boot-1")

	mountedAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID:     adapter.AdapterFUSELinux,
		TargetOS:      runtime.GOOS,
		MountViewFn:   func(_ context.Context, _ string, _ []adapter.PreparedRoot) error { return nil },
		UnmountViewFn: func(_ context.Context, _ string, _ string) error { return nil },
	})

	fx.mountedAdp = mountedAdp
	return fx
}

// coordinatorOnBoot opens the fixture's recovery state as an engine started in boot does.
func (fx *recoveryFixture) coordinatorOnBoot(boot string) *recovery.Coordinator {
	fx.t.Helper()
	coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir:         filepath.Join(fx.baseDir, "recovery"),
		CheckpointStore: fx.cpStore,
		GitStore:        fx.gitMgr.Store(),
		GitManager:      fx.gitMgr,
		CurrentBootID:   boot,
		MountReconciler: recovery.ConnectionReconciler{},
	})
	if err != nil {
		testutil.FailErr(fx.t, "recovery.NewCoordinator failed", err)
	}
	return coord
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
}

func (fx *recoveryFixture) prepareRequest(viewID string) adapter.PrepareRequest {
	return adapter.PrepareRequest{
		ViewID:     viewID,
		BackingDir: filepath.Join(fx.baseDir, "backing-"+viewID),
		RuntimeDir: filepath.Join(fx.baseDir, "runtime"),
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: fx.trunkDir, IsPrimary: true},
		},
	}
}

func TestFaultInjectionAllSevenPhasesAndQuarantine(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()
	const workerID = "worker-faults"

	if err := fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion,
		WorkerID:      workerID,
		ViewID:        "view-init",
		TaskID:        "task-1",
		ProjectID:     "proj-1",
		AdapterID:     fx.mountedAdp.ID(),
	}); err != nil {
		testutil.FailErr(t, "fx.coord.SaveWorkerJournal failed", err)
	}

	view1, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-init"))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, view1.ViewID) }()

	qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
	if _, err := view1.Core.WriteFile(qpApp, []byte("package main // cpA\n"), 0o644); err != nil {
		testutil.FailErr(t, "view1.Core.WriteFile failed", err)
	}

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             view1.Core,
		Store:            fx.cpStore,
		WorkerID:         workerID,
		TaskID:           "task-1",
		ProjectID:        "proj-1",
		SourceGeneration: "gen-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		Callbacks: checkpoint.BarrierCallbacks{
			CommitRetention: func(cCtx context.Context, cpID string, blobs, gitObjs []string) error {
				return fx.coord.CommitCheckpointRetention(cCtx, workerID, cpID, blobs, gitObjs, nil)
			},
		},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)

	// Publish valid baseline Checkpoint A.
	resA, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-A"})
	if err != nil || resA.Manifest.CheckpointID != "cp-A" {
		t.Fatalf("publish cp-A: %v", err)
	}
	if err := fx.coord.RecordTransition(workerID, view1.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-A", "publish", nil, false); err != nil {
		testutil.FailErr(t, "fx.coord.RecordTransition failed", err)
	}

	// Inject fault during barrier_flush and publication (leaving a half-written manifest.json.tmp for cp-B).
	if _, err := view1.Core.WriteFile(qpApp, []byte("package main // unsealed-B\n"), 0o644); err != nil {
		testutil.FailErr(t, "view1.Core.WriteFile failed", err)
	}
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{
		CheckpointID: "cp-B-half",
		FaultInjector: func(stage checkpoint.FaultStage) error {
			if stage == checkpoint.FaultBeforeManifestSync {
				return errors.New("injected crash before manifest sync")
			}
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "injected crash before manifest sync") {
		t.Fatalf("expected injected crash before manifest sync during cp-B-half publication, got %v", err)
	}
	// Stage a half-written manifest.json.tmp to simulate crash before rename.
	halfDir := filepath.Join(fx.cpStore.RootDir(), "checkpoints", "cp-B-half")
	_ = os.MkdirAll(halfDir, 0o700)
	writeFile(t, filepath.Join(halfDir, "manifest.json.tmp"), `{"checkpoint_id":"cp-B-half"}`)

	if _, err := fx.coord.VerifyCheckpointReconstructible(ctx, "cp-B-half"); !errors.Is(err, recovery.ErrIncompleteCheckpoint) {
		t.Fatalf("expected ErrIncompleteCheckpoint for half-written manifest, got %v", err)
	}

	// Independently interrupt and recover each phase so every phase's salvage path is exercised. Each
	// interruption ends in a reboot: within one boot an interrupted edit is resumed, not salvaged.
	phases := []recovery.TransitionPhase{
		recovery.PhasePreparation,
		recovery.PhaseActiveMutation,
		recovery.PhasePublication,
		recovery.PhaseRefImport,
		recovery.PhaseFilePromotion,
		recovery.PhaseRelease,
	}
	for i, ph := range phases {
		unknown := ph == recovery.PhaseActiveMutation
		if err := fx.coord.RecordTransition(workerID, view1.ViewID, ph, recovery.StateBegin, "cp-A", "op-"+string(ph), []layeredfs.QualifiedPath{qpApp}, unknown); err != nil {
			t.Fatalf("record begin %s: %v", ph, err)
		}
		fx.coord = fx.coordinatorOnBoot(fmt.Sprintf("boot-%d", i+2))
		newViewID := fmt.Sprintf("view-recovered-%d", i+1)
		recRes, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
			WorkerID:           workerID,
			ExpectedTaskID:     "task-1",
			ExpectedProjectID:  "proj-1",
			NewViewID:          newViewID,
			Adapter:            fx.mountedAdp,
			PrepareReq:         fx.prepareRequest(newViewID),
			PreviousViewID:     view1.ViewID,
			PreviousBackingDir: view1.BackingDir,
		})
		if err != nil {
			t.Fatalf("RecoverWorkerView after interrupted %s: %v", ph, err)
		}
		_, _ = fx.mountedAdp.Release(ctx, recRes.ViewID)
		if recRes.CurrentCheckpointID != "cp-A" || recRes.QuarantinedWork == nil {
			t.Fatalf("phase %s: expected cp-A and quarantined work, got cp=%q quarantined=%+v", ph, recRes.CurrentCheckpointID, recRes.QuarantinedWork)
		}
		if len(recRes.QuarantinedWork.AffectedPaths) == 0 {
			t.Fatalf("phase %s: expected affected paths in quarantined record, got %+v", ph, recRes.QuarantinedWork)
		}
	}

	inv, err := fx.coord.LoadInventory()
	testutil.FailErr(t, "fx.coord.LoadInventory failed", err)
	var hasRetained, hasInterrupted, hasRuntime bool
	for _, e := range inv.Entries {
		switch e.Bucket {
		case recovery.BucketRetainedWorkerResults:
			hasRetained = true
		case recovery.BucketInterruptedWorkingData:
			hasInterrupted = true
		case recovery.BucketDisposableRuntimeCache:
			hasRuntime = true
		}
	}
	if !hasRetained || !hasInterrupted || !hasRuntime {
		t.Fatalf("expected all 3 inventory buckets populated, got retained=%t interrupted=%t runtime=%t", hasRetained, hasInterrupted, hasRuntime)
	}
}

func TestOverwriteAndDeleteAfterCheckpointACrashReconstructsA(t *testing.T) {
	// [process-crash evidence, not physical power-loss proof]
	fx := newRecoveryFixture(t)
	ctx := t.Context()
	const workerID = "worker-overwrite-delete"

	_ = fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion,
		WorkerID:      workerID,
		ViewID:        "view-a",
		TaskID:        "task-a",
		ProjectID:     "proj-a",
		AdapterID:     fx.mountedAdp.ID(),
	})

	viewA, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-a"))
	testutil.FailErr(t, "fx.mountedAdp.Prepare failed", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, viewA.ViewID) }()

	qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
	qpKeep := layeredfs.QualifiedPath{RootID: "primary", Rel: "keep.txt"}
	qpSub := layeredfs.QualifiedPath{RootID: "primary", Rel: "sub/dir.txt"}
	qpAdded := layeredfs.QualifiedPath{RootID: "primary", Rel: "added_in_a.txt"}

	_, _ = viewA.Core.WriteFile(qpApp, []byte("package main // checkpoint-A\n"), 0o644)
	_, _ = viewA.Core.WriteFile(qpAdded, []byte("created-in-A\n"), 0o644)
	_ = viewA.Core.Unlink(qpSub, false)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             viewA.Core,
		Store:            fx.cpStore,
		WorkerID:         workerID,
		TaskID:           "task-a",
		ProjectID:        "proj-a",
		SourceGeneration: "gen-a",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	if _, err := pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-A"}); err != nil {
		testutil.FailErr(t, "pub.Publish failed", err)
	}
	_ = fx.coord.RecordTransition(workerID, viewA.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-A", "publish", nil, false)

	// Later unsealed work: overwrite app.go, delete keep.txt and added_in_a.txt, then lose power, so
	// the next engine starts in another boot and working storage is not trusted.
	_, err = viewA.Core.WriteFile(qpApp, []byte("CORRUPTED AFTER A\n"), 0o644)
	testutil.FailErr(t, "unsealed overwrite app.go", err)
	testutil.FailErr(t, "unsealed unlink keep.txt", viewA.Core.Unlink(qpKeep, false))
	testutil.FailErr(t, "unsealed unlink added_in_a.txt", viewA.Core.Unlink(qpAdded, false))
	if gotDirty, rErr := viewA.Core.ReadFile(qpApp); rErr != nil || string(gotDirty) != "CORRUPTED AFTER A\n" {
		t.Fatalf("expected unsealed overwrite visible before crash, got %q err=%v", string(gotDirty), rErr)
	}
	_ = fx.coord.RecordTransition(workerID, viewA.ViewID, recovery.PhaseActiveMutation, recovery.StateBegin, "cp-A", "post_a_edits", nil, true)
	fx.coord = fx.coordinatorOnBoot("boot-2")

	assertRestoredA := func(label string, core *layeredfs.Core) {
		t.Helper()
		gotApp, err := core.ReadFile(qpApp)
		if err != nil || !bytes.Equal(gotApp, []byte("package main // checkpoint-A\n")) {
			t.Fatalf("%s: expected app.go from cp-A, got %q err=%v", label, string(gotApp), err)
		}
		gotKeep, err := core.ReadFile(qpKeep)
		if err != nil || !bytes.Equal(gotKeep, []byte("keep-v0\n")) {
			t.Fatalf("%s: expected keep.txt intact from cp-A, got %q err=%v", label, string(gotKeep), err)
		}
		gotAdded, err := core.ReadFile(qpAdded)
		if err != nil || !bytes.Equal(gotAdded, []byte("created-in-A\n")) {
			t.Fatalf("%s: expected added_in_a.txt restored from cp-A, got %q err=%v", label, string(gotAdded), err)
		}
		if _, err := core.Lstat(qpSub); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: expected sub/dir.txt deleted in cp-A, got err=%v", label, err)
		}
	}

	rec1, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
		WorkerID:           workerID,
		ExpectedTaskID:     "task-a",
		ExpectedProjectID:  "proj-a",
		NewViewID:          "view-rec-1",
		Adapter:            fx.mountedAdp,
		PrepareReq:         fx.prepareRequest("view-rec-1"),
		PreviousViewID:     viewA.ViewID,
		PreviousBackingDir: viewA.BackingDir,
	})
	if err != nil {
		t.Fatalf("RecoverWorkerView 1: %v", err)
	}
	defer func() { _, _ = fx.mountedAdp.Release(ctx, rec1.ViewID) }()
	assertRestoredA("rec1", rec1.PreparedView.Core)

	// Verify idempotent retry of RecoverWorkerView.
	rec2, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
		WorkerID:          workerID,
		ExpectedTaskID:    "task-a",
		ExpectedProjectID: "proj-a",
		NewViewID:         "view-rec-2",
		Adapter:           fx.mountedAdp,
		PrepareReq:        fx.prepareRequest("view-rec-2"),
	})
	if err != nil {
		t.Fatalf("RecoverWorkerView idempotent retry: %v", err)
	}
	defer func() { _, _ = fx.mountedAdp.Release(ctx, rec2.ViewID) }()
	assertRestoredA("rec2", rec2.PreparedView.Core)
}

// losesContentAfterPrepare takes the checkpoint's content away once the next view is prepared.
type losesContentAfterPrepare struct {
	adapter.Adapter
	blobs    string
	prepared *adapter.PreparedView
}

func (a *losesContentAfterPrepare) Prepare(ctx context.Context, req adapter.PrepareRequest) (*adapter.PreparedView, error) {
	view, err := a.Adapter.Prepare(ctx, req)
	a.prepared = view
	return view, errors.Join(err, os.RemoveAll(a.blobs))
}

// A view recovery cannot fill is gone with its Git, so the worker's folder asks for neither.
func TestAnUnfinishedRecoveryLeavesNoViewBound(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		t.Run(kind, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			var adp adapter.Adapter = fx.mountedAdp
			if kind == "copied" {
				adp = adapter.NewEagerCopyAdapter()
			}
			const workerID = "worker-unfinished"
			testutil.FailErr(t, "journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
				FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: "view-a",
				TaskID: "task-a", ProjectID: "proj-a", AdapterID: adp.ID(),
			}))
			view, err := adp.Prepare(t.Context(), fx.prepareRequest("view-a"))
			testutil.FailErr(t, "prepare", err)
			_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // A\n"), 0o644)
			testutil.FailErr(t, "edit", err)
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				Core: view.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task-a", ProjectID: "proj-a", SourceGeneration: "gen-a",
				SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			})
			testutil.FailErr(t, "publisher", err)
			_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-A"})
			testutil.FailErr(t, "publish", err)
			testutil.FailErr(t, "record", fx.coord.RecordTransition(workerID, view.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-A", "publish", nil, false))
			_, err = adp.Release(t.Context(), view.ViewID)
			testutil.FailErr(t, "release", err)
			fx.coord = fx.coordinatorOnBoot("boot-2")

			losing := &losesContentAfterPrepare{Adapter: adp, blobs: filepath.Join(fx.cpStore.RootDir(), "blobs")}
			if _, err := fx.coord.RecoverWorkerView(t.Context(), recovery.RecoverRequest{
				WorkerID: workerID, NewViewID: "view-b", Adapter: losing, PrepareReq: fx.prepareRequest("view-b"),
			}); err == nil {
				t.Fatal("a view without its content was recovered")
			}
			if losing.prepared == nil {
				t.Fatal("recovery prepared no view")
			}
			if _, managed, err := privategit.WorkerViewFolder(fx.gitMgr, losing.prepared.PrimaryWorkPath, workerID); managed || err != nil {
				t.Fatalf("the abandoned view still answers for the worker: managed=%t err=%v", managed, err)
			}
			if _, err := adp.CommandAccess("view-b"); err == nil {
				t.Fatal("the adapter still serves the abandoned view")
			}
		})
	}
}

// blocksGitLeasesOnRelease settles the view and then keeps its Git leases from being released.
type blocksGitLeasesOnRelease struct {
	adapter.Adapter
	leases string
}

func (a *blocksGitLeasesOnRelease) Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error) {
	receipt, err := a.Adapter.Release(ctx, viewID)
	return receipt, errors.Join(err, os.Chmod(a.leases, 0o500))
}

// The private Git of a view recovery could neither fill nor release is still released by the next
// settlement, although the view was never recorded before. Either its Git or the view itself stays.
func TestSettlementReleasesTheGitOfAnAbandonedView(t *testing.T) {
	for _, kind := range []string{"mounted", "copied", "mounted view stays"} {
		t.Run(kind, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			var adp adapter.Adapter = fx.mountedAdp
			if kind == "copied" {
				adp = adapter.NewEagerCopyAdapter()
			}
			const workerID = "worker-abandoned"
			testutil.FailErr(t, "journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
				FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: "view-a",
				TaskID: "task-a", ProjectID: "proj-a", AdapterID: adp.ID(),
			}))
			view, err := adp.Prepare(t.Context(), fx.prepareRequest("view-a"))
			testutil.FailErr(t, "prepare", err)
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				Core: view.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task-a", ProjectID: "proj-a", SourceGeneration: "gen-a",
				SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			})
			testutil.FailErr(t, "publisher", err)
			// Git refuses this HEAD after the new view's repository exists, so filling the view fails.
			_, err = pub.Publish(t.Context(), checkpoint.PublishRequest{
				CheckpointID: "cp-A", PrivateGit: checkpoint.PrivateGitSnapshot{HeadRef: "refs/heads/invalid..branch"},
			})
			testutil.FailErr(t, "publish", err)
			testutil.FailErr(t, "record", fx.coord.RecordTransition(workerID, view.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-A", "publish", nil, false))
			_, err = adp.Release(t.Context(), view.ViewID)
			testutil.FailErr(t, "release", err)
			fx.coord = fx.coordinatorOnBoot("boot-2")

			before := fx.gitMgr.Store().ActiveLeases()
			leases := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
			t.Cleanup(func() { _ = os.Chmod(leases, 0o700) })
			var failing adapter.Adapter = &blocksGitLeasesOnRelease{Adapter: adp, leases: leases}
			if kind == "mounted view stays" {
				failing = &releaseTrackingAdapter{Adapter: adp, releaseErr: errors.New("mount in use")}
			}
			if _, err := fx.coord.RecoverWorkerView(t.Context(), recovery.RecoverRequest{
				WorkerID: workerID, NewViewID: "view-b", Adapter: failing, PrepareReq: fx.prepareRequest("view-b"),
			}); err == nil {
				t.Fatal("a view whose Git could not be restored was recovered")
			}
			if fx.gitMgr.Store().ActiveLeases() == before {
				t.Fatal("the failed release left no Git lease to settle")
			}

			testutil.FailErr(t, "restore leases", os.Chmod(leases, 0o700))
			if kind == "mounted view stays" {
				_, err := adp.Release(t.Context(), "view-b")
				testutil.FailErr(t, "disconnect the view that stayed", err)
			}
			if report := fx.coord.RecoverWorkerRuntime(t.Context(), workerID); !report.Deletable() {
				t.Fatalf("settlement: %+v", report)
			}
			if got := fx.gitMgr.Store().ActiveLeases(); got != before {
				t.Fatalf("%d Git leases after settlement, want %d", got, before)
			}
			if _, kept, err := fx.coord.LoadMountIdentity(workerID, "view-b"); err != nil || kept {
				t.Fatalf("a settled view kept its identity: kept=%t err=%v", kept, err)
			}
		})
	}
}

// An engine that did not record how files were kept left records that must still load.
func TestAnInterruptedRecordWithoutLinkedOrUnkeptPathsLoads(t *testing.T) {
	fx := newRecoveryFixture(t)
	dir := filepath.Join(fx.baseDir, "recovery", "interrupted", "workers", "worker-old", "round-old")
	record := `{"format_version":1,"id":"intr-worker-old-view-old","worker_id":"worker-old","view_id":"view-old",
"round_id":"round-old","quarantine_dir":"` + filepath.Join(dir, "intr-worker-old-view-old") + `","interrupted_phase":"release","interrupted_op":"cancel",
"affected_paths":[{"root_id":"primary","rel":"app.go"}],"unknown_scope":false,"created_at":"2026-01-02T03:04:05Z"}`
	writeFile(t, filepath.Join(dir, "intr-worker-old-view-old.json"), record)
	records, err := fx.coord.ListInterruptedRecords("worker-old")
	testutil.FailErr(t, "load the record", err)
	if len(records) != 1 || len(records[0].AffectedPaths) != 1 || records[0].LinkedPaths != nil || records[0].UnkeptPaths != nil {
		t.Fatalf("records %+v", records)
	}
}

// An engine that exits in the same boot leaves working storage its next start resumes: the
// worker's unsealed renames, deletions and edits come back and nothing is quarantined.
func TestSameBootEngineExitResumesUnsealedWork(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()
	const workerID = "worker-resume"
	testutil.FailErr(t, "journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: "view-a",
		TaskID: "task-a", ProjectID: "proj-a", AdapterID: fx.mountedAdp.ID(),
	}))
	viewA, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-a"))
	testutil.FailErr(t, "prepare", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, viewA.ViewID) }()
	qp := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
	_, err = viewA.Core.WriteFile(qp("app.go"), []byte("package main // checkpoint-A\n"), 0o644)
	testutil.FailErr(t, "edit", err)
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: viewA.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task-a", ProjectID: "proj-a", SourceGeneration: "gen-a",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
	})
	testutil.FailErr(t, "publisher", err)
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-A"})
	testutil.FailErr(t, "publish", err)
	testutil.FailErr(t, "record", fx.coord.RecordTransition(workerID, viewA.ViewID, recovery.PhasePublication, recovery.StateCommitted, "cp-A", "publish", nil, false))

	_, err = viewA.Core.WriteFile(qp("app.go"), []byte("unsealed after A\n"), 0o644)
	testutil.FailErr(t, "unsealed edit", err)
	testutil.FailErr(t, "unsealed rename", viewA.Core.Rename(qp("keep.txt"), qp("kept.txt")))
	testutil.FailErr(t, "unsealed delete", viewA.Core.Unlink(qp("sub/dir.txt"), false))
	// The engine exits: its view is gone from this adapter and its storage stays where it was.
	_, _ = fx.mountedAdp.Release(ctx, viewA.ViewID)

	rec, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
		WorkerID: workerID, ExpectedTaskID: "task-a", ExpectedProjectID: "proj-a", NewViewID: "view-resumed",
		Adapter: fx.mountedAdp, PrepareReq: fx.prepareRequest("view-resumed"),
		PreviousViewID: viewA.ViewID, PreviousBackingDir: viewA.BackingDir,
	})
	testutil.FailErr(t, "recover", err)
	defer func() { _, _ = fx.mountedAdp.Release(ctx, rec.ViewID) }()
	if rec.CurrentCheckpointID != "cp-A" || rec.ResumedWorkingState == nil || rec.QuarantinedWork != nil || rec.ViewID != viewA.ViewID || rec.PreparedView.BackingDir != viewA.BackingDir {
		t.Fatalf("recovery did not resume: %+v", rec)
	}
	if _, managed, err := privategit.WorkerViewFolder(fx.gitMgr, rec.PreparedView.PrimaryWorkPath, workerID); err != nil || !managed {
		t.Fatalf("the worker's Git does not find its folder after recovery: managed %t, %v", managed, err)
	}
	core := rec.PreparedView.Core
	if got, err := core.ReadFile(qp("app.go")); err != nil || string(got) != "unsealed after A\n" {
		t.Fatalf("app.go = %q %v", got, err)
	}
	if got, err := core.ReadFile(qp("kept.txt")); err != nil || string(got) != "keep-v0\n" {
		t.Fatalf("kept.txt = %q %v", got, err)
	}
	for _, gone := range []string{"keep.txt", "sub/dir.txt"} {
		if _, err := core.Stat(qp(gone)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s came back: %v", gone, err)
		}
	}
}

type releaseTrackingAdapter struct {
	adapter.Adapter
	released   []string
	releaseErr error
}

func (a *releaseTrackingAdapter) Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error) {
	a.released = append(a.released, viewID)
	if a.releaseErr != nil {
		return adapter.ReleaseReceipt{ViewID: viewID, AdapterID: a.ID(), ReasonCode: adapter.ReasonCleanupFailed}, a.releaseErr
	}
	return a.Adapter.Release(ctx, viewID)
}

func TestFinishRecoveryReleasesNewViewOnJournalFailureButPreservesResumedView(t *testing.T) {
	t.Run("fresh_reconstructed_view_released_and_errors_joined", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		const workerID = "worker-finish-fail"

		viewA, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-a"))
		testutil.FailErr(t, "prepare view-a", err)
		defer func() { _, _ = fx.mountedAdp.Release(ctx, viewA.ViewID) }()

		qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
		_, err = viewA.Core.WriteFile(qpApp, []byte("package main // cp-A\n"), 0o644)
		testutil.FailErr(t, "write app.go", err)
		pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core: viewA.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task-f", ProjectID: "proj-f", SourceGeneration: "gen-1",
			SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		})
		testutil.FailErr(t, "NewPublisher", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-A"})
		testutil.FailErr(t, "Publish cp-A", err)
		testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: viewA.ViewID,
			TaskID: "task-f", ProjectID: "proj-f", AdapterID: fx.mountedAdp.ID(), LastPublishedCheckpointID: "cp-A",
		}))

		// Move to another boot so recovery reconstructs a fresh view from cp-A, then block journal writes.
		coord2 := fx.coordinatorOnBoot("boot-2")
		journalsDir := filepath.Join(fx.baseDir, "recovery", "journals")
		testutil.FailErr(t, "chmod journals 0500", os.Chmod(journalsDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(journalsDir, 0o700) })

		wantRelErr := errors.New("injected release failure")
		wrapped := &releaseTrackingAdapter{Adapter: fx.mountedAdp, releaseErr: wantRelErr}
		_, err = coord2.RecoverWorkerView(ctx, recovery.RecoverRequest{
			WorkerID: workerID, ExpectedTaskID: "task-f", ExpectedProjectID: "proj-f",
			NewViewID: "view-rec-unowned", Adapter: wrapped, PrepareReq: fx.prepareRequest("view-rec-unowned"),
			PreviousViewID: viewA.ViewID, PreviousBackingDir: viewA.BackingDir,
		})
		if err == nil {
			t.Fatal("expected RecoverWorkerView to fail when SaveWorkerJournal cannot write")
		}
		if !errors.Is(err, wantRelErr) {
			t.Fatalf("expected joined release error %v, got %v", wantRelErr, err)
		}
		if len(wrapped.released) != 1 || wrapped.released[0] != "view-rec-unowned" {
			t.Fatalf("expected newly reconstructed view released, got %v", wrapped.released)
		}

		// The view is still live, so the next settlement must be able to find it.
		if _, kept, err := coord2.LoadMountIdentity(workerID, "view-rec-unowned"); err != nil || !kept {
			t.Fatalf("a view that was not released lost its identity: kept=%t err=%v", kept, err)
		}
		testutil.FailErr(t, "restore journals 0700", os.Chmod(journalsDir, 0o700))
		_, err = fx.mountedAdp.Release(ctx, "view-rec-unowned")
		testutil.FailErr(t, "disconnect the unreleased view", err)
		if report := coord2.RecoverWorkerRuntime(ctx, workerID); !report.HadRuntime || !report.Deletable() {
			t.Fatalf("a retry did not settle the view: %+v", report)
		}
		if _, kept, err := coord2.LoadMountIdentity(workerID, "view-rec-unowned"); err != nil || kept {
			t.Fatalf("a settled view kept its identity: kept=%t err=%v", kept, err)
		}
	})

	t.Run("resumed_working_view_not_deleted_on_journal_failure", func(t *testing.T) {
		fx := newRecoveryFixture(t)
		ctx := t.Context()
		const workerID = "worker-resume-fail"

		viewA, err := fx.mountedAdp.Prepare(ctx, fx.prepareRequest("view-res-a"))
		testutil.FailErr(t, "prepare view-res-a", err)
		qpApp := layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}
		_, err = viewA.Core.WriteFile(qpApp, []byte("package main // cp-A\n"), 0o644)
		testutil.FailErr(t, "write app.go", err)
		pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core: viewA.Core, Store: fx.cpStore, WorkerID: workerID, TaskID: "task-r", ProjectID: "proj-r", SourceGeneration: "gen-1",
			SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
		})
		testutil.FailErr(t, "NewPublisher", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-A"})
		testutil.FailErr(t, "Publish cp-A", err)
		testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: viewA.ViewID,
			TaskID: "task-r", ProjectID: "proj-r", AdapterID: fx.mountedAdp.ID(),
			BootID: "boot-1", BackingDir: viewA.BackingDir, LastPublishedCheckpointID: "cp-A",
		}))
		_, err = viewA.Core.WriteFile(qpApp, []byte("precious-unsealed-work\n"), 0o644)
		testutil.FailErr(t, "write unsealed work", err)
		_, err = fx.mountedAdp.Release(ctx, viewA.ViewID)
		testutil.FailErr(t, "disconnect view", err)

		journalsDir := filepath.Join(fx.baseDir, "recovery", "journals")
		testutil.FailErr(t, "chmod journals 0500", os.Chmod(journalsDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(journalsDir, 0o700) })

		wrapped := &releaseTrackingAdapter{Adapter: fx.mountedAdp}
		_, err = fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
			WorkerID: workerID, ExpectedTaskID: "task-r", ExpectedProjectID: "proj-r",
			NewViewID: "view-res-new", Adapter: wrapped, PrepareReq: fx.prepareRequest("view-res-new"),
			PreviousViewID: viewA.ViewID, PreviousBackingDir: viewA.BackingDir,
		})
		if err == nil {
			t.Fatal("expected RecoverWorkerView to fail when SaveWorkerJournal cannot write")
		}
		if len(wrapped.released) != 0 {
			t.Fatalf("resumed view holds the only copy of work and must not be released, got %v", wrapped.released)
		}
		if _, statErr := os.Stat(viewA.BackingDir); statErr != nil {
			t.Fatalf("resumed view backing dir was removed: %v", statErr)
		}
		t.Cleanup(func() { _, _ = fx.mountedAdp.Release(context.Background(), viewA.ViewID) })
	})
}

func TestCancelAndReleasePropagatesGitReleaseFailureAndSucceedsOnRetry(t *testing.T) {
	fx := newRecoveryFixture(t)
	ctx := t.Context()
	const workerID = "worker-cancel-git-fail"

	req := fx.prepareRequest("view-cancel-git")
	req.WorkerID, req.GitInterceptor = workerID, fx.gitMgr
	view, err := fx.mountedAdp.Prepare(ctx, req)
	testutil.FailErr(t, "prepare view", err)

	_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package main // git\n"), 0o644)
	testutil.FailErr(t, "write app.go", err)
	commitOnBranch(t, privategit.NewGitExecutor(fx.gitMgr, view.ViewID), "feat-cancel", "app.go")

	testutil.FailErr(t, "save journal", fx.coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: view.ViewID,
		TaskID: "task-c", ProjectID: "proj-c", AdapterID: fx.mountedAdp.ID(),
		BootID: "boot-1", BackingDir: view.BackingDir,
	}))
	testutil.FailErr(t, "acquire view claim", fx.coord.AcquireClaim(recovery.RetentionClaim{
		ClaimID: "claim-view-" + view.ViewID, Kind: recovery.ClaimActiveView,
		HolderID: workerID, WorkerID: workerID, ViewID: view.ViewID,
	}))

	// Block GitManager.ReleaseView from removing its lease file on the first CancelAndRelease call.
	leasesBefore := fx.gitMgr.Store().ActiveLeases()
	if leasesBefore == 0 {
		t.Fatal("expected at least one active git lease before CancelAndRelease")
	}
	leasesDir := filepath.Join(fx.gitMgr.Store().RootDir(), "leases")
	testutil.FailErr(t, "chmod leases 0500", os.Chmod(leasesDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(leasesDir, 0o700) })

	if _, err := fx.coord.CancelAndRelease(ctx, recovery.CancelReleaseRequest{
		WorkerID: workerID, ViewID: view.ViewID, Adapter: fx.mountedAdp, View: view,
	}); err == nil {
		t.Fatal("expected CancelAndRelease to return error when GitManager.ReleaseView fails")
	}
	if got := fx.gitMgr.Store().ActiveLeases(); got != leasesBefore {
		t.Fatalf("ActiveLeases after failed CancelAndRelease = %d, want %d", got, leasesBefore)
	}

	// Verify release was NOT recorded as committed while GitManager.ReleaseView failed.
	jAfterFail, err := fx.coord.LoadWorkerJournal(workerID)
	testutil.FailErr(t, "load journal after failed release", err)
	if jAfterFail.ActivePhase != recovery.PhaseRelease {
		t.Fatalf("journal ActivePhase = %q, want %q (must not record release committed on GitManager failure)", jAfterFail.ActivePhase, recovery.PhaseRelease)
	}

	// Restore leases directory permissions and verify a repeated CancelAndRelease finishes cleanly
	// and actually releases the retained Git lease.
	testutil.FailErr(t, "restore leases 0700", os.Chmod(leasesDir, 0o700))
	res, err := fx.coord.CancelAndRelease(ctx, recovery.CancelReleaseRequest{
		WorkerID: workerID, ViewID: view.ViewID, Adapter: fx.mountedAdp, View: view,
	})
	testutil.FailErr(t, "retry CancelAndRelease", err)
	if !res.ReleaseReceipt.Settled {
		t.Fatalf("expected Settled=true on retry CancelAndRelease, got %+v", res.ReleaseReceipt)
	}
	if got := fx.gitMgr.Store().ActiveLeases(); got != 0 {
		t.Fatalf("ActiveLeases after retry CancelAndRelease = %d, want 0", got)
	}
	jFinal, err := fx.coord.LoadWorkerJournal(workerID)
	testutil.FailErr(t, "load journal after retry", err)
	if jFinal.ActivePhase != "" {
		t.Fatalf("expected committed release to clear ActivePhase, got %q", jFinal.ActivePhase)
	}
}
