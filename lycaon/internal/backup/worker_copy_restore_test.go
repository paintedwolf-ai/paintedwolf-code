//go:build darwin || linux

package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestRestoreKeepsUnpublishedWorkerChanges(t *testing.T) {
	for _, location := range []string{"local", "placed"} {
		for _, method := range []string{"clone", "copy"} {
			t.Run(location+"/"+method, func(t *testing.T) {
				project := t.TempDir()
				if location == "placed" {
					volume, ran := testvolume.New(t, testvolume.Movable)
					if ran {
						return
					}
					project = volume.Dir(t, "project")
				}
				checkCopyRestore(t, project, location == "placed", method == "clone")
			})
		}
	}
}

func checkCopyRestore(t *testing.T, project string, placed, clone bool) {
	t.Helper()
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	state := testbaseline.DataDir(t, database)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, project)
	t.Cleanup(func() {
		_, err := workerplacement.Purge(context.WithoutCancel(ctx), state)
		testutil.FailErr(t, "remove placement", err)
	})
	for _, file := range []string{"edit", "remove", "keep"} {
		testutil.FailErr(t, "write original", os.WriteFile(filepath.Join(project, file), []byte(file), 0o644))
	}
	gittest.InitCommit(t, project, "original")
	branches := enginepaths.WorkerBranchesRootUnder(state)
	if placed && !clone {
		// Resume a reservation on a disk where cloning is no longer available.
		_, err := workerplacement.Decide(ctx, workerplacement.Request{
			StateRoot: state, StateBranches: branches, ProjectKey: enginepaths.ProjectKey(project), JobID: "job",
			AttachedRoots: []string{project}, SourceRoots: []string{project},
			Probe: func(context.Context, string) (bool, error) { return true, nil },
		})
		testutil.FailErr(t, "reserve worker folder", err)
	}
	fs := workspace.Filesystem{CloneFile: testvolume.CopyAsClone}
	if !clone {
		fs.CloneFile = func(string, string) (bool, error) { return false, nil }
	}
	m := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), fs)
	b, err := m.CreateWorkerWorkspace(ctx, project, "job")
	testutil.FailErr(t, "prepare worker", err)
	if (b.Preparation.PlacementFolder != "") != placed || b.Preparation.Clonable != clone {
		t.Fatalf("wrong preparation: %+v", b.Preparation)
	}
	rel, ok, err := workerplacement.LogicalFromPhysical(state, b.Root)
	if !ok || err != nil {
		t.Fatalf("resolve worker %s: %v", b.Root, err)
	}
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at)
		VALUES('job',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID, rel)
	testutil.FailErr(t, "bind worker", err)
	testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(b.Root, "edit"), []byte("changed"), 0o644))
	testutil.FailErr(t, "add", os.WriteFile(filepath.Join(b.Root, "add"), []byte("new"), 0o644))
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(b.Root, "remove")))
	gittest.CommitAll(t, b.Root, "worker changes")
	want := workerCopyChanges(t, state, b.Root)
	oid := strings.TrimSpace(gittest.Run(t, b.Root, "rev-parse", "HEAD"))
	opts := backup.CreateOpts{ConfigDir: state, DBPath: filepath.Join(state, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
	archive := filepath.Join(t.TempDir(), "worker.zip")
	_, err = backup.Create(ctx, opts, archive)
	testutil.FailErr(t, "back up", err)
	for part := range enginepaths.CopyRecords {
		path := filepath.Join(enginepaths.MetaDirForBranchRoot(b.Root), part.Name())
		testutil.FailErr(t, "set aside "+part.Name(), os.Rename(path, path+".hidden"))
		_, err := backup.Create(ctx, opts, filepath.Join(t.TempDir(), "incomplete.zip"))
		testutil.FailErr(t, "put back "+part.Name(), os.Rename(path+".hidden", path))
		if !errors.Is(err, backup.ErrCaptureIncomplete) {
			t.Fatalf("capture without %s: %v", part.Name(), err)
		}
	}
	testutil.FailErr(t, "disconnect original", m.SettleBranchRuntime(ctx, b.Root, nil))
	restored := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: restored, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage", err)
	testutil.FailErr(t, "restore", backup.ApplyPending(ctx, restored))
	tree := filepath.Join(restored, filepath.FromSlash(rel))
	if got := strings.TrimSpace(gittest.Run(t, tree, "rev-parse", "HEAD")); got != oid {
		t.Errorf("restored commit %q, want %q", got, oid)
	}
	if got := workerCopyChanges(t, restored, tree); !slices.Equal(got, want) {
		t.Errorf("restored changes %v, want %v", got, want)
	}
	roots, err := workspace.BranchRootRefs(tree)
	testutil.FailErr(t, "read restored roots", err)
	testutil.FailErr(t, "simulate a restore without the base record", os.Remove(enginepaths.StatManifestForBranchRoot(tree)))
	if _, supported, err := workspace.BranchTreeChanges(ctx, restored, tree, roots); !supported || err == nil {
		t.Fatalf("missing base: supported=%t err=%v", supported, err)
	}
}

func workerCopyChanges(t *testing.T, state, root string) []workspacebaseline.Change {
	t.Helper()
	roots, err := workspace.BranchRootRefs(root)
	testutil.FailErr(t, "read layout", err)
	changes, ok, err := workspace.BranchTreeChanges(t.Context(), state, root, roots)
	if err != nil || !ok || len(changes) != 3 {
		t.Fatalf("read changes: got %v, supported=%v err=%v", changes, ok, err)
	}
	slices.SortFunc(changes, func(a, b workspacebaseline.Change) int { return strings.Compare(a.Path, b.Path) })
	return changes
}

func TestCopiedWorkerSurvivesBackupRestoreAndSecondBackup(t *testing.T) {
	runCase := func(t *testing.T, name string, seedProject func(t *testing.T, project string), editWorker func(t *testing.T, root string), wantCount int, verifyRestored func(t *testing.T, tree string)) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			project := t.TempDir()
			seedProject(t, project)

			database := testdbfixture.Open(t, "store.db")
			state := testbaseline.DataDir(t, database)
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, project)
			t.Cleanup(func() {
				_, err := workerplacement.Purge(context.WithoutCancel(ctx), state)
				testutil.FailErr(t, "remove placement", err)
			})

			branches := enginepaths.WorkerBranchesRootUnder(state)
			fs := workspace.Filesystem{CloneFile: func(string, string) (bool, error) { return false, nil }}
			m := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), fs)
			b, err := m.CreateWorkerWorkspace(ctx, project, "job")
			testutil.FailErr(t, "prepare copied worker", err)
			rel, ok, err := workerplacement.LogicalFromPhysical(state, b.Root)
			if !ok || err != nil {
				t.Fatalf("resolve worker %s: %v", b.Root, err)
			}
			_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at)
				VALUES('job',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID, rel)
			testutil.FailErr(t, "bind worker", err)

			editWorker(t, b.Root)
			roots, err := workspace.BranchRootRefs(b.Root)
			testutil.FailErr(t, "read roots", err)
			want, supported, err := workspace.BranchTreeChanges(ctx, state, b.Root, roots)
			if err != nil || !supported || len(want) != wantCount {
				t.Fatalf("initial changes = %v (supported=%t err=%v), want %d changes", want, supported, err, wantCount)
			}
			slices.SortFunc(want, func(a, b workspacebaseline.Change) int { return strings.Compare(a.Path, b.Path) })

			opts := backup.CreateOpts{ConfigDir: state, DBPath: filepath.Join(state, "store.db"), SQLDB: database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
			archive1 := filepath.Join(t.TempDir(), "first.zip")
			_, err = backup.Create(ctx, opts, archive1)
			testutil.FailErr(t, "first backup", err)

			testutil.FailErr(t, "disconnect original", m.SettleBranchRuntime(ctx, b.Root, nil))
			restored := t.TempDir()
			_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: restored, ArchivePath: archive1, SchemaVersion: db.SchemaVersion})
			testutil.FailErr(t, "stage first backup", err)
			testutil.FailErr(t, "apply first backup", backup.ApplyPending(ctx, restored))

			tree := filepath.Join(restored, filepath.FromSlash(rel))
			restoredRoots, err := workspace.BranchRootRefs(tree)
			testutil.FailErr(t, "read restored roots", err)
			got, supported, err := workspace.BranchTreeChanges(ctx, restored, tree, restoredRoots)
			if err != nil || !supported {
				t.Fatalf("restored changes = %v (supported=%t err=%v)", got, supported, err)
			}
			slices.SortFunc(got, func(a, b workspacebaseline.Change) int { return strings.Compare(a.Path, b.Path) })
			if !slices.Equal(got, want) {
				t.Fatalf("restored changes = %v, want %v", got, want)
			}
			if verifyRestored != nil {
				verifyRestored(t, tree)
			}

			// Back up the restored state a second time to verify every required copy
			// directory (including an empty pristine folder) survived restore.
			restoredDBPath := filepath.Join(restored, "store.db")
			restoredDB, err := db.Open(restoredDBPath)
			testutil.FailErr(t, "open restored store", err)
			defer func() { _ = restoredDB.Close() }()
			opts2 := backup.CreateOpts{ConfigDir: restored, DBPath: restoredDBPath, SQLDB: restoredDB, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
			archive2 := filepath.Join(t.TempDir(), "second.zip")
			_, err = backup.Create(ctx, opts2, archive2)
			testutil.FailErr(t, "second backup after restore", err)
		})
	}

	runCase(t, "relative_parent_symlink",
		func(t *testing.T, project string) {
			testutil.FailErr(t, "write target", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
			testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(project, "sub"), 0o755))
			testutil.FailErr(t, "symlink", os.Symlink("../a.txt", filepath.Join(project, "sub", "link")))
		},
		func(t *testing.T, root string) {
			testutil.FailErr(t, "edit target", os.WriteFile(filepath.Join(root, "a.txt"), []byte("changed\n"), 0o644))
			testutil.FailErr(t, "add file", os.WriteFile(filepath.Join(root, "added.txt"), []byte("new\n"), 0o644))
		},
		2,
		func(t *testing.T, tree string) {
			for label, path := range map[string]string{
				"working":  filepath.Join(tree, "sub", "link"),
				"pristine": filepath.Join(enginepaths.PristineTreeForBranchRoot(tree), "primary", "sub", "link"),
			} {
				target, err := os.Readlink(path)
				testutil.FailErr(t, "readlink "+label, err)
				if target != "../a.txt" {
					t.Errorf("%s symlink target = %q, want ../a.txt", label, target)
				}
			}
		},
	)

	runCase(t, "empty_project",
		func(t *testing.T, _ string) {},
		func(t *testing.T, root string) {
			testutil.FailErr(t, "add file in empty project", os.WriteFile(filepath.Join(root, "first.txt"), []byte("created\n"), 0o644))
		},
		1,
		func(t *testing.T, tree string) {
			info, err := os.Lstat(enginepaths.PristineTreeForBranchRoot(tree))
			testutil.FailErr(t, "stat restored pristine", err)
			if !info.IsDir() {
				t.Fatalf("restored pristine is not a directory")
			}
		},
	)
}
