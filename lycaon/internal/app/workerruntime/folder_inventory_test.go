package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRestartAccountsForEntireWorkerFolder(t *testing.T) {
	for _, multiple := range []bool{false, true} {
		for _, name := range []string{"", "beside", ".git/config", "nested/.paintedwolf/file", "nested/.git/HEAD"} {
			label := "single"
			if multiple {
				label = "multiple"
			}
			t.Run(label+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				database := testdbfixture.Open(t, "inventory.db")
				testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
				data := testbaseline.DataDir(t, database)
				root, project := enginepaths.WorkerBranchesRootUnder(data), t.TempDir()
				engine := New(database, nil, worker.WorkersConfig{})
				engine.BranchRoot = root
				id, err := engine.Queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: "parent", AgentType: "implementer", Prompt: "Edit", Brief: "Edit", ExecutionTarget: api.ExecutionTargetLocal,
					WorkspacePath: project, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
				})
				testutil.FailErr(t, "enqueue", err)
				dir := enginepaths.JobBranchDir(root, project, id)
				roots := []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: project, IsPrimary: true}}
				base := dir
				testutil.FailErr(t, "make branch", os.MkdirAll(dir, 0o755))
				if multiple {
					roots = append(roots, workspace.JobMetaRoot{ID: "other", Label: "other", Path: t.TempDir()})
					for _, r := range roots {
						child, err := projectroot.BranchDirForID(r.ID)
						testutil.FailErr(t, "map root", err)
						testutil.FailErr(t, "make root", os.MkdirAll(filepath.Join(dir, child), 0o755))
						if r.IsPrimary && name != "beside" {
							base = filepath.Join(dir, child)
						}
					}
				}
				testutil.FailErr(t, "save layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(dir), workspace.JobMeta{SnapshotComplete: true, Roots: roots}))
				path := filepath.Join(base, name)
				if name != "" {
					testutil.FailErr(t, "make parent", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "write edit", os.WriteFile(path, []byte(id), 0o600))
				}
				rel, err := filepath.Rel(data, dir)
				testutil.FailErr(t, "relative folder", err)
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = 'orphaned', workspace_relpath = ? WHERE id = ?`, rel, id)
				testutil.FailErr(t, "end job", err)
				_, err = engine.ReconcileWorkerSandboxes(ctx, []string{project})
				testutil.FailErr(t, "restart", err)
				got, err := os.ReadFile(path)
				if name == "" && !errors.Is(err, os.ErrNotExist) || name != "" && (err != nil || string(got) != id) {
					t.Fatalf("after restart %q holds %q (%v), job %s", path, got, err, id)
				}
			})
		}
	}
}
