package recovery_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeletionSurvivesEvictionAfterProcessExit(t *testing.T) {
	const workerID, viewID = "worker-delete", "view-delete"
	deleted := layeredfs.QualifiedPath{RootID: "primary", Rel: "keep.txt"}
	ctx := t.Context()
	if base := os.Getenv("PW_DELETE_WORKER_TEST_DIR"); base != "" {
		fx := &recoveryFixture{t: t, baseDir: base, trunkDir: filepath.Join(base, "trunk")}
		adp := adaptertest.NewMounted(adaptertest.MountedConfig{
			AdapterID: adapter.AdapterFUSELinux, TargetOS: runtime.GOOS,
			MountViewFn: func(context.Context, string, []adapter.PreparedRoot) error { return nil },
		})
		view, err := adp.Prepare(ctx, fx.prepareRequest(viewID))
		testutil.FailErr(t, "prepare mounted view", err)
		store, err := checkpoint.NewStore(filepath.Join(base, "cpstore"))
		testutil.FailErr(t, "open checkpoint store", err)
		coord, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
			RootDir: filepath.Join(base, "recovery"), CheckpointStore: store, CurrentBootID: "boot-1",
		})
		testutil.FailErr(t, "open recovery coordinator", err)
		_, err = view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package saved\n"), 0o644)
		testutil.FailErr(t, "write checkpoint file", err)
		pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
			Core: view.Core, Store: store, WorkerID: workerID, TaskID: "task-a", ProjectID: "proj-a", SourceGeneration: "gen-a",
			SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: fx.trunkDir, IsPrimary: true}},
			Callbacks: checkpoint.BarrierCallbacks{
				CommitRetention: func(ctx context.Context, id string, blobs, git []string) error {
					return coord.CommitCheckpointRetention(ctx, workerID, id, blobs, git, nil)
				},
			},
		})
		testutil.FailErr(t, "publisher", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "cp-delete"})
		testutil.FailErr(t, "publish", err)
		testutil.FailErr(t, "save checkpoint identity", coord.SaveWorkerJournal(recovery.WorkerLifecycleJournal{
			FormatVersion: recovery.FormatVersion, WorkerID: workerID, ViewID: viewID, BackingDir: view.BackingDir,
			TaskID: "task-a", ProjectID: "proj-a", AdapterID: adp.ID(), LastPublishedCheckpointID: "cp-delete",
		}))
		testutil.FailErr(t, "delete after checkpoint", view.Core.Unlink(deleted, false))
		return // Exit without a final checkpoint or view release.
	}

	for _, name := range []string{"resume", "clear_then_resume"} {
		t.Run(name, func(t *testing.T) {
			fx := newRecoveryFixture(t)
			exe, err := os.Executable()
			testutil.FailErr(t, "locate worker subprocess", err)
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestDeletionSurvivesEvictionAfterProcessExit$")
			cmd.Env = append(os.Environ(), "PW_DELETE_WORKER_TEST_DIR="+fx.baseDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("worker exit: %v\n%s", err, out)
			}
			coord := fx.coordinatorOnBoot("boot-1")
			j, err := coord.LoadWorkerJournal(workerID)
			testutil.FailErr(t, "load worker after exit", err)
			if name == "clear_then_resume" {
				rep, err := coord.EvictDisposableWorkingMaterial(t.Context(), workerID, viewID, j.BackingDir)
				if !errors.Is(err, recovery.ErrEvictUnsealedWorkRefused) {
					t.Errorf("expected refusal to evict unsealed deletion, got report=%+v err=%v", rep, err)
				}
			}
			rec, err := coord.RecoverWorkerView(t.Context(), recovery.RecoverRequest{
				WorkerID: workerID, ExpectedTaskID: "task-a", ExpectedProjectID: "proj-a", NewViewID: "reopened",
				Adapter: fx.mountedAdp, PrepareReq: fx.prepareRequest("reopened"),
				PreviousViewID: viewID, PreviousBackingDir: j.BackingDir,
			})
			testutil.FailErr(t, "recover after exit", err)
			defer func() { _, _ = fx.mountedAdp.Release(t.Context(), rec.ViewID) }()
			core := rec.PreparedView.Core
			if got, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}); err != nil || string(got) != "package saved\n" {
				t.Fatalf("checkpoint file = %q, %v", got, err)
			}
			if got, err := core.ReadFile(deleted); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("deleted file after recovery = %q (%v), resumed=%+v, quarantine=%+v", got, err, rec.ResumedWorkingState, rec.QuarantinedWork)
			}
		})
	}
}
