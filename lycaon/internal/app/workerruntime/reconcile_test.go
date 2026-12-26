package workerruntime

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSandboxReconciliationPreservesDetachedDurableWorker(t *testing.T) {
	database := testdbfixture.Open(t, "reconcile.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	runtime := New(database, nil, worker.WorkersConfig{})
	runtime.BranchRoot = enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database))
	detached, current := t.TempDir(), t.TempDir()
	id, err := runtime.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", AgentType: "implementer", Prompt: "Inspect source", Brief: "Inspect source", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue retained worker", err)
	retained := enginepaths.JobBranchDir(runtime.BranchRoot, detached, "lane.1")
	rel, err := filepath.Rel(filepath.Dir(runtime.BranchRoot), retained)
	testutil.FailErr(t, "relative branch", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = ?, status = 'failed' WHERE id = ?`, rel, id)
	testutil.FailErr(t, "bind detached worker", err)
	orphan := enginepaths.JobBranchDir(runtime.BranchRoot, detached, "orphan")
	for _, dir := range []string{retained, orphan} {
		testutil.FailErr(t, "create sandbox", os.MkdirAll(dir, 0755))
		testutil.FailErr(t, "write sandbox evidence", os.WriteFile(filepath.Join(dir, "evidence.txt"), []byte("worker evidence"), 0600))
	}

	testbaseline.SettledPreparation(t, detached, orphan)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runtime.ReconcileWorkerSandboxes(canceled, []string{detached}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reconciliation returned %v", err)
	}
	for _, dir := range []string{retained, orphan} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("failed reconciliation removed %s: %v", dir, err)
		}
	}
	removed, err := runtime.ReconcileWorkerSandboxes(t.Context(), []string{current})
	testutil.FailErr(t, "reconcile detached root", err)
	if removed == 0 {
		t.Fatal("detached orphan sandboxes were retained")
	}
	content, err := os.ReadFile(filepath.Join(retained, "evidence.txt"))
	testutil.FailErr(t, "read retained worker evidence", err)
	if string(content) != "worker evidence" {
		t.Fatalf("retained evidence changed: %q", content)
	}
	for _, dir := range []string{orphan} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("detached orphan remains at %s: %v", dir, err)
		}
	}
	if task, ok, err := runtime.Tasks.ReadTask(t.Context(), id); err != nil || !ok || task.ID != id || task.WorkspaceRoot != retained {
		t.Fatalf("worker after cleanup: %+v err=%v", task, err)
	}
	removed, err = runtime.ReconcileWorkerSandboxes(t.Context(), []string{current})
	testutil.FailErr(t, "repeat reconciliation", err)
	if removed != 0 {
		t.Fatalf("repeat reconciliation removed %d paths", removed)
	}

	// Durable references are required before deleting any snapshotted sandbox.
	unresolved := enginepaths.JobBranchDir(runtime.BranchRoot, current, "unresolved")
	testutil.FailErr(t, "create unresolved sandbox", os.MkdirAll(unresolved, 0755))
	testutil.FailErr(t, "close unavailable durable queue", database.Close())
	if _, err := runtime.ReconcileWorkerSandboxes(t.Context(), []string{current}); err == nil {
		t.Fatal("unavailable durable queue authorized sandbox cleanup")
	}
	for _, dir := range []string{retained, unresolved} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("failed durable lookup removed %s: %v", dir, err)
		}
	}
}

func TestProjectOpenKeepsOnlyReferencedWorkerFolders(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "reopen.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	root := enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database))
	project := t.TempDir()
	for _, status := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete} {
		for _, keep := range []bool{false, true} {
			q := New(database, nil, worker.WorkersConfig{}).Queue
			id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", AgentType: "implementer", Prompt: "Inspect source", Brief: "Inspect source", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "enqueue job", err)
			dir := enginepaths.JobBranchDir(root, project, id)
			testutil.FailErr(t, "create branch", os.MkdirAll(dir, 0o755))
			// Both copies can be reconstructed. Only the recorded owner differs.
			testutil.FailErr(t, "record copy", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(dir), workspace.JobMeta{
				Roots:            []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: project, IsPrimary: true}},
				SnapshotComplete: true,
			}))
			for _, path := range []string{project, dir} {
				testutil.FailErr(t, "record evidence", os.WriteFile(filepath.Join(path, "edit"), []byte(id), 0o600))
			}
			rel, err := filepath.Rel(filepath.Dir(root), dir)
			testutil.FailErr(t, "relative branch", err)
			_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = ?, merge_status = 'aborted', workspace_relpath = CASE WHEN ? THEN ? END WHERE id = ?`, status, keep, rel, id)
			testutil.FailErr(t, "record settlement", err)
			for start := range 2 {
				engine := New(database, nil, worker.WorkersConfig{})
				engine.BranchRoot = root
				engine.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
				engine.Queue.Branches.SetWorkerWorkspaceManager(engine.Workspace)
				removed, err := engine.ReconcileWorkerSandboxes(ctx, []string{project})
				want := 0
				if !keep && start == 0 {
					want = 1
				}
				if err != nil || removed != want {
					t.Fatalf("%s keep=%v start=%d removed=%d err=%v", status, keep, start, removed, err)
				}
				raw, err := os.ReadFile(filepath.Join(dir, "edit"))
				if keep && (err != nil || string(raw) != id) || !keep && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s keep=%v start=%d bytes=%q err=%v", status, keep, start, raw, err)
				}
			}
		}
	}
}

func TestRestartAccountsForEveryFileOfAnEndedJob(t *testing.T) {
	for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted} {
		t.Run(string(status), func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "release.db")
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			data := testbaseline.DataDir(t, database)
			root, project := enginepaths.WorkerBranchesRootUnder(data), t.TempDir()
			original := bytes.Repeat([]byte("a"), 3<<20)
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(project, "photo"), original, 0o600))
			for _, modified := range []bool{false, true} {
				q := New(database, nil, worker.WorkersConfig{}).Queue
				id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
					ParentSessionID: "parent", AgentType: "implementer", Prompt: "Edit", Brief: "Edit", ExecutionTarget: api.ExecutionTargetLocal,
					WorkspacePath: project, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
				})
				testutil.FailErr(t, "enqueue", err)
				dir := enginepaths.JobBranchDir(root, project, id)
				testutil.FailErr(t, "make folder", os.MkdirAll(dir, 0o755))
				testbaseline.RecordBranch(t, "root", project, dir)
				path := filepath.Join(dir, "photo")
				testutil.FailErr(t, "copy photo", os.WriteFile(path, original, 0o600))
				baseline := testbaseline.Durable(t, "root", database, id, dir)
				stamp := time.Unix(0, 1798282613200058506)
				testutil.FailErr(t, "install captured photo timestamp", os.Chtimes(path, stamp, stamp))
				data102, err := base64.StdEncoding.DecodeString("H4sIAAAAAAAA/+zXzYrTUBQH8HOTwXGETtxFkIHjbgaK+IHuBGu8OGEyraa31K5KpLdtMB+1ubpwpXUnbroQX8mFj9FHcOGiC2k01o+CgkgX/n+LBP7JOTecrE77QRAbzcN8mkaGr9N5EoJuMxPRDhHZtGZ9zSqCfm+HLr/9UFsV78/Jebc//4MaAAAAAAAA+B/MbGvXdV3xSpvoUaKHcaKL8mJ7oWwoyapxJ5BcRoeTyIxZyYeK74f+aSPs8Yns1bmIn2v2m0rekyE3W4qbnSCoc2riVPezYsOjYhxdu3HzS6t1mk+iJ083dsoHm+Ikzh73TTQdafNzq4FOtNGDX4qOuK1C31N17vrquNVRHLa6/t2R2HUPDsTLS+UQ0iiLh7ow1d36YRRVevhMT4s4z76d8d1M2DuW3kn1xq2rR9W5q91cOEtyltv+8QAAAAAAAADwL1jConPl/r8gZ7HtrwEAAAAAAACAv3Fxz7XP1Pas2tnJODf5FaILH9/PTt98ei1efA4AAP//qnxa9AAwAAA=")
				testutil.FailErr(t, "decode the released manifest", err)
				z, err := gzip.NewReader(bytes.NewReader(data102))
				testutil.FailErr(t, "open compressed manifest", err)
				body, err := io.ReadAll(z)
				testutil.FailErr(t, "read released manifest", err)
				testutil.FailErr(t, "close compressed manifest", z.Close())
				testutil.FailErr(t, "remove fresh manifest", os.Remove(baseline))
				testutil.FailErr(t, "install released manifest", os.WriteFile(baseline, body, 0o600))
				baseID, err := workspacebaseline.ID(baseline)
				testutil.FailErr(t, "baseline ID", err)
				if modified {
					stat, err := os.Stat(path)
					testutil.FailErr(t, "stat", err)
					testutil.FailErr(t, "unlanded edit", os.WriteFile(path, bytes.Repeat([]byte("b"), len(original)), 0o600))
					testutil.FailErr(t, "restore time", os.Chtimes(path, stat.ModTime(), stat.ModTime()))
				}
				rel, err := filepath.Rel(data, dir)
				testutil.FailErr(t, "stored path", err)
				_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = ?, workspace_relpath = ?, workspace_baseline_id = ? WHERE id = ?`, status, rel, baseID, id)
				testutil.FailErr(t, "store ended job", err)
				if !modified {
					// Stop after settlement, then after committing release but before removal.
					runtime := New(database, nil, worker.WorkersConfig{})
					runtime.Queue.Branches.SetWorkerWorkspaceManager(stopAfterRelease{workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})})
					_, releaseErr := runtime.Queue.Branches.ReleaseDisposedBranches(ctx)
					testutil.FailErr(t, "release after settlement", releaseErr)
					task, found, err := runtime.Tasks.ReadTask(ctx, id)
					if err != nil || !found || task.WorkspaceRoot != "" {
						t.Fatalf("release left a job reference: %+v %v", task, err)
					}
					if _, err := os.Stat(path); err != nil {
						t.Fatalf("release removed the tree before the sweep: %v", err)
					}
				}
				for start := range 2 {
					engine := New(database, nil, worker.WorkersConfig{})
					engine.BranchRoot = root
					engine.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
					engine.Queue.Branches.SetWorkerWorkspaceManager(engine.Workspace)
					_, err = engine.ReconcileWorkerSandboxes(ctx, []string{project})
					testutil.FailErr(t, "restart", err)
					got, err := os.ReadFile(path)
					if modified && (err != nil || !bytes.Equal(got, bytes.Repeat([]byte("b"), len(original)))) ||
						!modified && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("start %d modified=%v retained bytes=%d err=%v", start, modified, len(got), err)
					}
				}
			}
		})
	}
}

func TestRestartReleasesOnlyProvenRetiredPreparations(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "refresh.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	root := enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database))
	project := t.TempDir()
	const body = "original"
	testutil.FailErr(t, "project file", os.WriteFile(filepath.Join(project, "file"), []byte(body), 0o600))
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "editor", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	for index, id := range []string{"unchanged", "edited", "current"} {
		dir := enginepaths.JobBranchDir(root, project, id)
		testutil.FailErr(t, "create lane", os.MkdirAll(dir, 0o755))
		testbaseline.RecordBranch(t, "root", project, dir)
		data := body
		if id == "edited" {
			data = "unsealed"
		}
		testutil.FailErr(t, "lane content", os.WriteFile(filepath.Join(dir, "file"), []byte(data), 0o600))
		_, err := records.RecordPreparation(ctx, actor, workerrecords.Op{ID: id}, w.WorkerID, workerrecords.Preparation{
			PreparationRef: dir, BindingGeneration: int64(index + 1),
		})
		testutil.FailErr(t, "publish lane", err)
	}
	// No cleanup between publishing the successor and starting a fresh runtime.
	for start := range 2 {
		engine := New(database, nil, worker.WorkersConfig{})
		engine.BranchRoot = root
		engine.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
		engine.Queue.Branches.SetWorkerWorkspaceManager(engine.Workspace)
		_, err = engine.ReconcileWorkerSandboxes(ctx, []string{project})
		testutil.FailErr(t, "restart", err)
		for id, want := range map[string]string{"unchanged": "", "edited": "unsealed", "current": body} {
			got, err := os.ReadFile(filepath.Join(enginepaths.JobBranchDir(root, project, id), "file"))
			if want == "" && !errors.Is(err, os.ErrNotExist) || want != "" && (err != nil || string(got) != want) {
				t.Fatalf("start %d lane %s got %q err=%v", start, id, got, err)
			}
		}
	}
}
