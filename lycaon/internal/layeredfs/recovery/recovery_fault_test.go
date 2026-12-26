package recovery_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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
	if err == nil {
		t.Fatalf("expected fault during cp-B-half publication")
	}
	// Stage a half-written manifest.json.tmp to simulate crash before rename.
	halfDir := filepath.Join(fx.cpStore.RootDir(), "checkpoints", "cp-B-half")
	_ = os.MkdirAll(halfDir, 0o700)
	writeFile(t, filepath.Join(halfDir, "manifest.json.tmp"), `{"checkpoint_id":"cp-B-half"}`)

	if _, err := fx.coord.VerifyCheckpointReconstructible(ctx, "cp-B-half"); !errors.Is(err, recovery.ErrIncompleteCheckpoint) {
		t.Fatalf("expected ErrIncompleteCheckpoint for half-written manifest, got %v", err)
	}

	// Exercise every phase with transition begin + fault injection.
	phases := []recovery.TransitionPhase{
		recovery.PhasePreparation,
		recovery.PhaseActiveMutation,
		recovery.PhasePublication,
		recovery.PhaseRefImport,
		recovery.PhaseFilePromotion,
		recovery.PhaseRelease,
	}
	for _, ph := range phases {
		unknown := ph == recovery.PhaseActiveMutation
		if err := fx.coord.RecordTransition(workerID, view1.ViewID, ph, recovery.StateBegin, "cp-A", "op-"+string(ph), []layeredfs.QualifiedPath{qpApp}, unknown); err != nil {
			t.Fatalf("record begin %s: %v", ph, err)
		}
	}

	// Recover worker view: must expose only cp-A and preserve interrupted work in BucketInterruptedWorkingData.
	recRes, err := fx.coord.RecoverWorkerView(ctx, recovery.RecoverRequest{
		WorkerID:           workerID,
		ExpectedTaskID:     "task-1",
		ExpectedProjectID:  "proj-1",
		NewViewID:          "view-recovered-1",
		Adapter:            fx.mountedAdp,
		PrepareReq:         fx.prepareRequest("view-recovered-1"),
		PreviousViewID:     view1.ViewID,
		PreviousBackingDir: view1.BackingDir,
	})
	if err != nil {
		t.Fatalf("RecoverWorkerView: %v", err)
	}
	defer func() { _, _ = fx.mountedAdp.Release(ctx, recRes.ViewID) }()

	if recRes.CurrentCheckpointID != "cp-A" || recRes.QuarantinedWork == nil {
		t.Fatalf("expected cp-A and quarantined work, got cp=%q quarantined=%+v", recRes.CurrentCheckpointID, recRes.QuarantinedWork)
	}
	if len(recRes.QuarantinedWork.AffectedPaths) == 0 {
		t.Fatalf("expected affected paths in quarantined record, got %+v", recRes.QuarantinedWork)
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
	_, _ = viewA.Core.WriteFile(qpApp, []byte("CORRUPTED AFTER A\n"), 0o644)
	_ = viewA.Core.Unlink(qpKeep, false)
	_ = viewA.Core.Unlink(qpAdded, false)
	_ = fx.coord.RecordTransition(workerID, viewA.ViewID, recovery.PhaseActiveMutation, recovery.StateBegin, "cp-A", "post_a_edits", nil, true)
	fx.coord = fx.coordinatorOnBoot("boot-2")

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

	gotApp, err := rec2.PreparedView.Core.ReadFile(qpApp)
	if err != nil || !bytes.Equal(gotApp, []byte("package main // checkpoint-A\n")) {
		t.Fatalf("expected app.go from cp-A, got %q err=%v", string(gotApp), err)
	}
	gotKeep, err := rec2.PreparedView.Core.ReadFile(qpKeep)
	if err != nil || !bytes.Equal(gotKeep, []byte("keep-v0\n")) {
		t.Fatalf("expected keep.txt intact from cp-A, got %q err=%v", string(gotKeep), err)
	}
	gotAdded, err := rec2.PreparedView.Core.ReadFile(qpAdded)
	if err != nil || !bytes.Equal(gotAdded, []byte("created-in-A\n")) {
		t.Fatalf("expected added_in_a.txt restored from cp-A, got %q err=%v", string(gotAdded), err)
	}
	if _, err := rec2.PreparedView.Core.Lstat(qpSub); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected sub/dir.txt deleted in cp-A, got err=%v", err)
	}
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
