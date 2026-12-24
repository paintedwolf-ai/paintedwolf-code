package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A conflict is merged by itself only when every version of the file was read as
// text. A link and a file that cannot be read stay a choice for the coordinator, and
// landing without that choice changes nothing.
func TestConflictWithoutEveryVersionIsNeverMergedByItself(t *testing.T) {
	const name = "shared.txt"
	path := layeredfs.QualifiedPath{RootID: "primary", Rel: name}
	write := func(t *testing.T, file, content string) {
		t.Helper()
		testutil.FailErr(t, "write project file", os.WriteFile(file, []byte(content), 0o644))
	}
	for _, tc := range []struct {
		name string
		// seed makes the file both sides start from, work changes it for the
		// worker, and drift changes the project afterwards.
		seed, drift func(t *testing.T, file string)
		work        func(t *testing.T, core *layeredfs.Core)
	}{
		{
			name: "project file too large to read",
			seed: func(t *testing.T, file string) { write(t, file, "base\n") },
			work: func(t *testing.T, core *layeredfs.Core) {
				_, err := core.WriteFile(path, []byte("worker\n"), 0o644)
				testutil.FailErr(t, "worker edit", err)
			},
			drift: func(t *testing.T, file string) {
				write(t, file, strings.Repeat("project\n", promoteConflictMaxFileBytes/8+1))
			},
		},
		{
			name: "both sides changed a link",
			seed: func(t *testing.T, file string) {
				write(t, file+".base", "base\n")
				write(t, file+".project", "project\n")
				testutil.FailErr(t, "seed link", os.Symlink(name+".base", file))
			},
			work: func(t *testing.T, core *layeredfs.Core) {
				testutil.FailErr(t, "worker unlink", core.Unlink(path, false))
				_, err := core.Symlink(name+".worker", path)
				testutil.FailErr(t, "worker link", err)
			},
			drift: func(t *testing.T, file string) {
				testutil.FailErr(t, "remove link", os.Remove(file))
				testutil.FailErr(t, "project link", os.Symlink(name+".project", file))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sqlDB := testdbfixture.Open(t, "store.db")
			services := NewSQLServices(sqlDB, 8)
			primary := t.TempDir()
			file := filepath.Join(primary, name)
			testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, primary)
			tc.seed(t, file)

			jobID, err := services.Queue.Enqueue(ctx, api.WorkerTask{
				ID: "job", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
				AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			})
			testutil.FailErr(t, "enqueue", err)
			overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", jobID)
			testutil.FailErr(t, "create branch folder", os.MkdirAll(overlay, 0o755))
			core, err := layeredfs.New(layeredfs.Config{
				ViewID: "view", BackingDir: t.TempDir(),
				Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
			})
			testutil.FailErr(t, "open view", err)
			t.Cleanup(func() { _ = core.ReleaseView() })
			tc.work(t, core)

			store := openRecoveryCheckpointStore(t)
			publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
				WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID, SourceGeneration: "gen-1", Core: core, Store: store,
			})
			testutil.FailErr(t, "open publisher", err)
			_, err = publisher.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "chk", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish", err)
			bindRecoveryCheckpoint(t, overlay, primary, store, "chk")
			_, err = NewSQLStore(sqlDB).SetWorkerWorkspace(ctx, jobID, overlay, testbaseline.Durable(t, "root", sqlDB, jobID, primary))
			testutil.FailErr(t, "bind workspace", err)
			testutil.FailErr(t, "mark pending", services.Promotions.SetMergeStatus(ctx, jobID, api.WorkerMergeStatusPending))

			tc.drift(t, file)
			before, err := os.Lstat(file)
			testutil.FailErr(t, "stat project file", err)

			svc := &MergeService{Queue: services.Queue, Branches: services.Queue.Branches, Store: services.Promotions, DataDir: t.TempDir()}
			preview, err := svc.PreviewForSession(ctx, "parent", jobID, PromoteDetailFull, nil)
			testutil.FailErr(t, "preview", err)
			if len(preview.Conflicts) != 1 {
				t.Fatalf("conflicts = %+v, want one", preview.Conflicts)
			}
			if c := preview.Conflicts[0]; c.Primary != "" || c.BranchDelta != "" {
				t.Errorf("shows text that is not the project file's: %q, compared as %q", c.Primary, c.BranchDelta)
			}
			out, err := svc.PromoteOverlay(ctx, "parent", jobID, api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote", err)
			if out.Status == api.WorkerMergeStatusMerged || len(out.Conflicts) != 1 {
				t.Errorf("landed without a choice: status %q, conflicts %+v", out.Status, out.Conflicts)
			}
			if task, ok := services.Queue.Get(jobID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
				t.Errorf("result no longer waits for a choice: %+v", task)
			}
			after, err := os.Lstat(file)
			testutil.FailErr(t, "stat project file again", err)
			if after.Mode() != before.Mode() || after.Size() != before.Size() || !os.SameFile(before, after) {
				t.Errorf("project file was replaced: %v, was %v", after.Mode(), before.Mode())
			}
		})
	}
}
