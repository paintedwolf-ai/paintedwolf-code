//go:build darwin || linux

package recovery_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// TestMountedWorkerWorkflowCheckpointCrashRecoveryAndStackedPromotion runs on the host's real mounted
// adapter. Its views live under the test temp directory, so a killed run leaves them where the test
// runner reclaims them. It runs in full mode: in short mode the mount-free recovery tests and the
// adapters' own real-mount workflow tests cover its parts.
func TestMountedWorkerWorkflowCheckpointCrashRecoveryAndStackedPromotion(t *testing.T) {
	testutil.SkipIfShort(t, "three real mounts; mount-free recovery and the adapters' mounted workflows cover it")
	baseDir := t.TempDir()
	host := newMountedWorkflowHost()
	adp := host.adapter

	trunkDir := filepath.Join(baseDir, "trunk")
	if err := os.MkdirAll(filepath.Join(trunkDir, "src"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	gittest.Init(t, trunkDir)
	writeFile(t, filepath.Join(trunkDir, "README.md"), "trunk readme v0\n")
	writeFile(t, filepath.Join(trunkDir, "src", "app.go"), "package src // v0\n")
	gittest.CommitAll(t, trunkDir, "initial trunk commit")

	cpStore, err := checkpoint.NewStore(filepath.Join(baseDir, "cpstore"))
	testutil.FailErr(t, "checkpoint.NewStore failed", err)
	gitMgr, err := privategit.NewManager(privategit.ManagerConfig{
		BackingDir: filepath.Join(baseDir, "privategit"),
	})
	testutil.FailErr(t, "privategit.NewManager failed", err)

	views := watchMountedViews(t, adp)
	onBoot := func(boot string) *recovery.Coordinator {
		coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
			RootDir:         filepath.Join(baseDir, "recovery"),
			CheckpointStore: cpStore,
			GitStore:        gitMgr.Store(),
			GitManager:      gitMgr,
			CurrentBootID:   boot,
			MountReconciler: recovery.ConnectionReconciler{},
		})
		testutil.FailErr(t, "coordinator", err)
		return coord
	}
	coord := onBoot("boot-1")

	const parentWorkerID = "worker-nfs-parent"
	const parentViewID = "view-nfs-parent-1"
	parentReq := host.prepareRequest(baseDir, trunkDir, parentViewID, gitMgr)
	parentReq.WorkerID = parentWorkerID
	prepParent, err := adp.Prepare(t.Context(), parentReq)
	if err != nil {
		t.Fatalf("adp.Prepare parent: %v", err)
	}
	parentConnections := views.track(t, prepParent)

	// 1. Mutate files and commit over the live mount, then publish Checkpoint A.
	mountPath := prepParent.PrimaryWorkPath
	writeFile(t, filepath.Join(mountPath, "README.md"), "updated over nfs in cp-A\n")
	writeFile(t, filepath.Join(mountPath, "parent_feature.txt"), "parent-feature-v1\n")

	wtDir, finishPrep, managed, err := privategit.PrepareViewGitOperation(t.Context(), trunkDir, parentWorkerID)
	if err != nil || !managed || wtDir != mountPath {
		t.Fatalf("PrepareViewGitOperation: wt=%q managed=%t err=%v", wtDir, managed, err)
	}
	_ = finishPrep()

	gitExec := privategit.NewGitExecutor(gitMgr, parentViewID)
	if _, err := gitExec.Run(t.Context(), ".", "add", "README.md", "parent_feature.txt"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := gitExec.Run(t.Context(), ".", "commit", "-m", "parent commit A over the mount"); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	headOIDA, err := gitExec.Run(t.Context(), ".", "rev-parse", "HEAD")
	testutil.FailErr(t, "gitExec.Run failed", err)
	headOIDA = strings.TrimSpace(headOIDA)

	cpGitA, err := gitMgr.CaptureCheckpointGitState(t.Context(), parentViewID, "cp-nfs-A")
	if err != nil {
		t.Fatalf("CaptureCheckpointGitState: %v", err)
	}
	parentCallbacks := adaptertest.BarrierCallbacks(adp, parentViewID)
	parentCallbacks.CommitRetention = func(ctx context.Context, cpID string, blobs, gitObjs []string) error {
		return coord.CommitCheckpointRetention(ctx, parentWorkerID, cpID, blobs, gitObjs, nil)
	}
	parentPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:             prepParent.Core,
		Store:            cpStore,
		WorkerID:         parentWorkerID,
		TaskID:           "task-nfs",
		ProjectID:        "proj-nfs",
		SourceGeneration: "gen-nfs-1",
		SelectedRoots:    []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunkDir, IsPrimary: true}},
		Callbacks:        parentCallbacks,
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	if _, err := parentPub.Publish(t.Context(), checkpoint.PublishRequest{
		CheckpointID: "cp-nfs-A",
		PrivateGit: checkpoint.PrivateGitSnapshot{
			HeadRef:         cpGitA.HeadSymbolic,
			Refs:            cpGitA.Refs,
			RetainedObjects: cpGitA.Artifact.ReachableOIDs,
		},
	}); err != nil {
		t.Fatalf("Publish cp-nfs-A: %v", err)
	}
	testutil.FailErr(t, "save parent journal", coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
		FormatVersion:             recovery.FormatVersion,
		WorkerID:                  parentWorkerID,
		ViewID:                    parentViewID,
		TaskID:                    "task-nfs",
		ProjectID:                 "proj-nfs",
		AdapterID:                 adp.ID(),
		LastPublishedCheckpointID: "cp-nfs-A",
	}))

	// 2. Overwrite and delete cp-nfs-A files over the mount, then lose power before Checkpoint B
	// seals, so the next engine starts in another boot and does not trust working storage.
	writeFile(t, filepath.Join(mountPath, "README.md"), "corrupted unsealed edit after A\n")
	testutil.FailErr(t, "remove parent feature", os.Remove(filepath.Join(mountPath, "parent_feature.txt")))
	_, releaseBarrier, err := adp.CheckpointBarrier(t.Context(), parentViewID)
	testutil.FailErr(t, "flush parent", err)
	testutil.FailErr(t, "release parent barrier", releaseBarrier())
	if receipt, err := adp.Release(t.Context(), parentViewID); err != nil || !receipt.Settled {
		t.Fatalf("release parent: %+v err=%v", receipt, err)
	}
	views.requireAbsent(t, parentConnections)
	coord = onBoot("boot-2")

	// 3. RecoverWorkerView onto a fresh mount and verify cp-nfs-A is reconstructed and interrupted work is preserved.
	recRes, err := coord.RecoverWorkerView(t.Context(), recovery.RecoverRequest{
		WorkerID:           parentWorkerID,
		ExpectedTaskID:     "task-nfs",
		ExpectedProjectID:  "proj-nfs",
		NewViewID:          "view-nfs-parent-rec",
		Adapter:            adp,
		PrepareReq:         host.prepareRequest(baseDir, trunkDir, "view-nfs-parent-rec", gitMgr),
		PreviousViewID:     parentViewID,
		PreviousBackingDir: prepParent.BackingDir,
	})
	if err != nil {
		t.Fatalf("RecoverWorkerView over the mounted adapter: %v", err)
	}
	recConnections := views.track(t, recRes.PreparedView)
	t.Cleanup(func() {
		_, _ = adp.Release(context.Background(), recRes.ViewID)
		views.requireAbsent(t, recConnections)
	})
	if recRes.QuarantinedWork == nil {
		t.Fatalf("expected unsealed edits after cp-nfs-A to be preserved in QuarantinedWork")
	}
	recDir, finishRec, managed, err := privategit.PrepareViewGitOperation(t.Context(), recRes.PreparedView.PrimaryWorkPath, parentWorkerID)
	if err != nil || !managed || recDir != recRes.PreparedView.PrimaryWorkPath {
		t.Fatalf("the recovered worker's Git: dir=%q managed=%t err=%v", recDir, managed, err)
	}
	testutil.FailErr(t, "finish the recovered worker's Git", finishRec())

	childConnections := verifyRecoveredMountAndStackedChild(t, baseDir, trunkDir, cpStore, gitMgr, host, views, coord, recRes, headOIDA)
	views.requireAbsent(t, childConnections)
	views.requireAbsent(t, recConnections)
}

// projectState is what a person sees of the project: its branch and commit, its Git status and the
// content of every file.
func projectState(t *testing.T, dir string) string {
	t.Helper()
	var state strings.Builder
	state.WriteString(gittest.Run(t, dir, "symbolic-ref", "HEAD") + gittest.Run(t, dir, "for-each-ref"))
	state.WriteString(gittest.Run(t, dir, "status", "--porcelain"))
	testutil.FailErr(t, "read project", filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		raw, err := os.ReadFile(path)
		state.WriteString("\n" + path + "\n" + string(raw))
		return err
	}))
	return state.String()
}

func verifyRecoveredMountAndStackedChild(
	t *testing.T,
	baseDir, trunkDir string,
	cpStore *checkpoint.Store,
	gitMgr *privategit.Manager,
	host mountedWorkflowHost,
	views *mountedViews,
	coord *recovery.Coordinator,
	recRes *recovery.RecoveryResult,
	headOIDA string,
) []adapter.RecordedConnection {
	t.Helper()
	adp := host.adapter
	recMount := recRes.PreparedView.PrimaryWorkPath
	gotReadme, err := os.ReadFile(filepath.Join(recMount, "README.md"))
	if err != nil || string(gotReadme) != "updated over nfs in cp-A\n" {
		t.Fatalf("expected README.md from cp-nfs-A on recovered mount, got %q err=%v", string(gotReadme), err)
	}
	gotFeat, err := os.ReadFile(filepath.Join(recMount, "parent_feature.txt"))
	if err != nil || string(gotFeat) != "parent-feature-v1\n" {
		t.Fatalf("expected parent_feature.txt restored on recovered mount, got %q err=%v", string(gotFeat), err)
	}
	recGit := privategit.NewGitExecutor(gitMgr, recRes.ViewID)
	gotHead, err := recGit.Run(t.Context(), ".", "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(gotHead) != headOIDA {
		t.Fatalf("expected recovered HEAD %s, got %q err=%v", headOIDA, strings.TrimSpace(gotHead), err)
	}

	// 4. Prepare a stacked child worker over cp-nfs-A on a real mount.
	stacked, err := coord.PrepareStackedWorkerView(t.Context(), recovery.StackedViewRequest{
		ChildWorkerID:      "worker-nfs-child",
		ChildViewID:        "view-nfs-child",
		TaskID:             "task-nfs",
		ProjectID:          "proj-nfs",
		ParentCheckpointID: "cp-nfs-A",
		AdapterID:          adp.ID(),
		Prepare:            prepareStackedOver(adp, host.prepareRequest(baseDir, trunkDir, "view-nfs-child", gitMgr), "worker-nfs-child", gitMgr),
		Releaser:           adp,
	})
	if err != nil {
		t.Fatalf("PrepareStackedWorkerView over the mounted adapter: %v", err)
	}
	childConnections := views.track(t, stacked.PreparedView)

	childMount := stacked.PreparedView.PrimaryWorkPath
	if got, rErr := os.ReadFile(filepath.Join(childMount, "parent_feature.txt")); rErr != nil || string(got) != "parent-feature-v1\n" {
		t.Fatalf("stacked child mount missing parent_feature.txt: %q err=%v", string(got), rErr)
	}
	writeFile(t, filepath.Join(childMount, "child_nfs.txt"), "child-over-nfs\n")
	writeFile(t, filepath.Join(childMount, "README.md"), "updated by stacked child over nfs\n")

	childPub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core:              stacked.PreparedView.Core,
		Store:             cpStore,
		WorkerID:          "worker-nfs-child",
		TaskID:            "task-nfs",
		ProjectID:         "proj-nfs",
		SourceGeneration:  "gen-nfs-1",
		SelectedRoots:     []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunkDir, IsPrimary: true}},
		ParentCheckpoints: stacked.Parents.CheckpointIDs,
		Callbacks:         adaptertest.BarrierCallbacks(adp, stacked.ChildViewID),
	})
	testutil.FailErr(t, "checkpoint.NewPublisher failed", err)
	if _, err := childPub.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "cp-nfs-child-C"}); err != nil {
		t.Fatalf("Publish cp-nfs-child-C: %v", err)
	}

	promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{
		Store:       cpStore,
		TargetRoots: map[string]string{"primary": trunkDir},
		PrimaryRoot: "primary",
	})
	testutil.FailErr(t, "checkpoint.NewPromoter failed", err)
	if err := promoteStackedAndCommit(t, coord, recovery.StackedPromotionRequest{
		ChildCheckpointID: "cp-nfs-child-C",
		Unlanded:          []string{"cp-nfs-A"},
		TargetRoots:       map[string]string{"primary": trunkDir},
		Promoter:          promoter,
	}); err != nil {
		t.Fatalf("PromoteStackedCheckpoint: %v", err)
	}

	if got, rErr := os.ReadFile(filepath.Join(trunkDir, "parent_feature.txt")); rErr != nil || string(got) != "parent-feature-v1\n" {
		t.Fatalf("expected parent_feature.txt promoted to trunk, got %q err=%v", string(got), rErr)
	}
	if got, rErr := os.ReadFile(filepath.Join(trunkDir, "child_nfs.txt")); rErr != nil || string(got) != "child-over-nfs\n" {
		t.Fatalf("expected child_nfs.txt promoted to trunk, got %q err=%v", string(got), rErr)
	}

	// The landing leaves its files uncommitted. The releases must add nothing to it, although the
	// recovered parent's view still holds changes.
	if status := gittest.Run(t, trunkDir, "status", "--porcelain"); strings.TrimSpace(status) != "M README.md\n?? child_nfs.txt\n?? parent_feature.txt" {
		t.Fatalf("project status after the landing: %q", status)
	}
	landed := projectState(t, trunkDir)

	// Release both mounted views; the caller verifies no connection remains.
	if _, err := coord.CancelAndRelease(t.Context(), recovery.CancelReleaseRequest{
		WorkerID: "worker-nfs-child",
		ViewID:   stacked.ChildViewID,
		View:     stacked.PreparedView,
		Adapter:  adp,
	}); err != nil {
		t.Fatalf("CancelAndRelease child: %v", err)
	}
	if _, err := coord.CancelAndRelease(t.Context(), recovery.CancelReleaseRequest{
		WorkerID: "worker-nfs-parent",
		ViewID:   recRes.ViewID,
		View:     recRes.PreparedView,
		Adapter:  adp,
	}); err != nil {
		t.Fatalf("CancelAndRelease parent: %v", err)
	}
	if adp.IsViewActive(stacked.ChildViewID) || adp.IsViewActive(recRes.ViewID) {
		t.Fatalf("expected 0 active views after CancelAndRelease")
	}
	if released := projectState(t, trunkDir); released != landed {
		t.Fatalf("releasing the mounted views changed the project:\n%s\nwant what was landed:\n%s", released, landed)
	}
	return childConnections
}

// mountedWorkflowAdapter is what the workflow needs from a host's real mounted adapter.
type mountedWorkflowAdapter interface {
	adapter.Adapter
	adapter.ConnectionRecovery
	adapter.MountSupervisor
}

type mountedWorkflowHost struct {
	adapter      mountedWorkflowAdapter
	quiesce      func(context.Context, string) error
	flushClients func(context.Context, string) error
}

func (h mountedWorkflowHost) prepareRequest(baseDir, trunkDir, viewID string, gitMgr *privategit.Manager) adapter.PrepareRequest {
	return adapter.PrepareRequest{
		ViewID:          viewID,
		BackingDir:      filepath.Join(baseDir, "backing-"+viewID),
		RuntimeDir:      filepath.Join(baseDir, "runtime"),
		GitInterceptor:  gitMgr,
		QuiesceHook:     h.quiesce,
		FlushClientHook: h.flushClients,
		Grants: []adapter.RootGrant{
			{RootID: "primary", Label: "primary", SourcePath: trunkDir, IsPrimary: true},
		},
	}
}

// mountedViews remembers each view's recorded connections, because a settled release deletes the
// records. On every exit from the test it releases what remains and requires the kernel to hold none.
type mountedViews struct {
	adapter     mountedWorkflowAdapter
	viewIDs     []string
	connections []adapter.RecordedConnection
}

func watchMountedViews(t *testing.T, adp mountedWorkflowAdapter) *mountedViews {
	t.Helper()
	views := &mountedViews{adapter: adp}
	t.Cleanup(func() {
		for _, viewID := range views.viewIDs {
			receipt, err := adp.Release(context.Background(), viewID)
			if err != nil && receipt.ReasonCode != adapter.ReasonViewNotFound {
				t.Errorf("release %s: %+v err=%v", viewID, receipt, err)
			}
		}
		views.requireAbsent(t, views.connections)
	})
	return views
}

func (v *mountedViews) track(t *testing.T, view *adapter.PreparedView) []adapter.RecordedConnection {
	t.Helper()
	connections, err := adapter.LoadRecordedConnections(view.RuntimeViewDir)
	testutil.FailErr(t, "load recorded connections", err)
	if len(connections) == 0 {
		t.Fatalf("view %s recorded no connection", view.ViewID)
	}
	v.viewIDs = append(v.viewIDs, view.ViewID)
	v.connections = append(v.connections, connections...)
	return connections
}

// requireAbsent reads the kernel mount table through the adapter. This process serves these mounts,
// so settling one that remains reports it and never removes it.
func (v *mountedViews) requireAbsent(t *testing.T, connections []adapter.RecordedConnection) {
	t.Helper()
	for _, connection := range connections {
		settlement, err := v.adapter.SettleRecordedConnection(context.Background(), connection)
		if err != nil || settlement.Disposition != adapter.ConnectionAbsent {
			t.Errorf("connection at %s: %+v err=%v", connection.MountPath, settlement, err)
		}
	}
}
