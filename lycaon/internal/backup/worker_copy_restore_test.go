//go:build darwin || linux

package backup_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	testutil.FailErr(t, "disconnect original", m.SettleBranchRuntime(ctx, b.Root, nil).Report())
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
	runWorkerCopyCase(t, "relative_parent_symlink",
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
			for name, wantBody := range map[string]string{"a.txt": "changed\n", "added.txt": "new\n"} {
				got, err := os.ReadFile(filepath.Join(tree, name))
				testutil.FailErr(t, "read restored "+name, err)
				if string(got) != wantBody {
					t.Errorf("restored %s = %q, want %q", name, got, wantBody)
				}
			}
		},
	)

	runWorkerCopyCase(t, "empty_project",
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
			got, err := os.ReadFile(filepath.Join(tree, "first.txt"))
			testutil.FailErr(t, "read restored first.txt", err)
			if string(got) != "created\n" {
				t.Errorf("restored first.txt = %q, want %q", got, "created\n")
			}
		},
	)

	runWorkerCopyCase(t, "empty_project_unedited",
		func(t *testing.T, _ string) {},
		func(t *testing.T, _ string) {},
		0,
		func(t *testing.T, tree string) {
			for label, dir := range map[string]string{
				"working":  tree,
				"pristine": enginepaths.PristineTreeForBranchRoot(tree),
			} {
				info, err := os.Lstat(dir)
				testutil.FailErr(t, "stat restored "+label, err)
				if !info.IsDir() {
					t.Fatalf("restored %s is not a directory", label)
				}
			}
		},
	)

	runWorkerCopyCase(t, "all_files_deleted",
		func(t *testing.T, project string) {
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(project, "only.txt"), []byte("gone\n"), 0o644))
		},
		func(t *testing.T, root string) {
			testutil.FailErr(t, "delete only file", os.Remove(filepath.Join(root, "only.txt")))
		},
		1,
		func(t *testing.T, tree string) {
			info, err := os.Lstat(tree)
			testutil.FailErr(t, "stat restored working tree", err)
			if !info.IsDir() {
				t.Fatalf("restored working tree is not a directory")
			}
		},
	)
}

// runWorkerCopyCase backs up a copied worker, restores it, backs the result up again and
// restores that from upgrade recovery; the worker keeps its changes each time.
func runWorkerCopyCase(t *testing.T, name string, seedProject func(t *testing.T, project string), editWorker func(t *testing.T, root string), wantCount int, verifyRestored func(t *testing.T, tree string)) {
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
		testutil.FailErr(t, "validate live references", backup.ValidateLiveReferences(ctx, database, state))
		archive1 := filepath.Join(t.TempDir(), "first.zip")
		_, err = backup.Create(ctx, opts, archive1)
		testutil.FailErr(t, "first backup", err)

		testutil.FailErr(t, "disconnect original", m.SettleBranchRuntime(ctx, b.Root, nil).Report())
		restored := t.TempDir()
		_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: restored, ArchivePath: archive1, SchemaVersion: db.SchemaVersion})
		testutil.FailErr(t, "stage first backup", err)
		testutil.FailErr(t, "apply first backup", backup.ApplyPending(ctx, restored))

		tree := filepath.Join(restored, filepath.FromSlash(rel))
		assertWorkerChanges(t, restored, tree, want)
		if verifyRestored != nil {
			verifyRestored(t, tree)
		}

		// Back up the restored state a second time to verify every required copy
		// directory (including an empty pristine folder) survived restore.
		restoredDBPath := filepath.Join(restored, "store.db")
		restoredDB := testdbfixture.OpenPath(t, restoredDBPath)
		opts2 := backup.CreateOpts{ConfigDir: restored, DBPath: restoredDBPath, SQLDB: restoredDB, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}
		archive2 := filepath.Join(t.TempDir(), "second.zip")
		_, err = backup.Create(ctx, opts2, archive2)
		testutil.FailErr(t, "second backup after restore", err)

		// Exercise pre-upgrade copy and recovery restore on the restored state.
		plan, err := db.PlanUpgrade(ctx, restoredDB)
		testutil.FailErr(t, "plan upgrade", err)
		testutil.FailErr(t, "capture upgrade recovery", backup.CaptureUpgradeRecovery(ctx, opts2, plan, "1.0.1"))
		// Mutate the live tree after capture so restore must put back the saved bytes.
		strayPath := filepath.Join(tree, "post-capture-stray.txt")
		testutil.FailErr(t, "write stray file", os.WriteFile(strayPath, []byte("stray\n"), 0o644))
		for _, relFile := range []string{"a.txt", "added.txt", "first.txt"} {
			p := filepath.Join(tree, relFile)
			if _, statErr := os.Lstat(p); statErr == nil {
				testutil.FailErr(t, "corrupt "+relFile, os.WriteFile(p, []byte("corrupted\n"), 0o644))
			}
		}
		_, err = backup.StageLatestUpgradeRecovery(ctx, backup.StageOpts{ConfigDir: restored, DBPath: restoredDBPath, SQLDB: restoredDB, SchemaVersion: db.SchemaVersion})
		testutil.FailErr(t, "stage upgrade recovery", err)
		testutil.FailErr(t, "close restored db", restoredDB.Close())
		testutil.FailErr(t, "apply upgrade recovery", backup.ApplyPending(ctx, restored))
		if _, statErr := os.Lstat(strayPath); !os.IsNotExist(statErr) {
			t.Fatalf("post-capture stray file survived recovery restore: %v", statErr)
		}
		assertWorkerChanges(t, restored, tree, want)
		if verifyRestored != nil {
			verifyRestored(t, tree)
		}

		// Removing the unsealed worker tree from the retained list must be refused.
		stripped := stripRetainedBranchTrees(t, archive1)
		_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: t.TempDir(), ArchivePath: stripped, SchemaVersion: db.SchemaVersion})
		if !errors.Is(err, backup.ErrInvalid) {
			t.Fatalf("Stage without retained branch tree err = %v, want ErrInvalid", err)
		}
	})
}

func assertWorkerChanges(t *testing.T, state, tree string, want []workspacebaseline.Change) {
	t.Helper()
	roots, err := workspace.BranchRootRefs(tree)
	testutil.FailErr(t, "read restored roots", err)
	got, supported, err := workspace.BranchTreeChanges(t.Context(), state, tree, roots)
	if err != nil || !supported {
		t.Fatalf("restored changes = %v (supported=%t err=%v)", got, supported, err)
	}
	slices.SortFunc(got, func(a, b workspacebaseline.Change) int { return strings.Compare(a.Path, b.Path) })
	if !slices.Equal(got, want) {
		t.Fatalf("restored changes = %v, want %v", got, want)
	}
}

func stripRetainedBranchTrees(t *testing.T, archivePath string) string {
	t.Helper()
	raw, err := os.ReadFile(archivePath)
	testutil.FailErr(t, "read archive", err)
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	testutil.FailErr(t, "open archive", err)
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, entry := range zr.File {
		rc, openErr := entry.Open()
		testutil.FailErr(t, "open entry", openErr)
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		testutil.FailErr(t, "read entry", readErr)
		if entry.Name == "manifest.json" {
			var manifest backup.Manifest
			testutil.FailErr(t, "decode manifest", json.Unmarshal(data, &manifest))
			manifest.RetainedBranchTrees = nil
			data, err = json.MarshalIndent(manifest, "", "  ")
			testutil.FailErr(t, "encode manifest", err)
		}
		w, createErr := zw.Create(entry.Name)
		testutil.FailErr(t, "create entry", createErr)
		_, writeErr := w.Write(data)
		testutil.FailErr(t, "write entry", writeErr)
	}
	testutil.FailErr(t, "close archive", zw.Close())
	dst := filepath.Join(t.TempDir(), "stripped.zip")
	testutil.FailErr(t, "write stripped archive", os.WriteFile(dst, out.Bytes(), 0o600))
	return dst
}

func TestUpgradeRecoveryPreservesLeftoverFolderWithDamagedLayout(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	state := testbaseline.DataDir(t, database)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	dbPath := filepath.Join(state, "store.db")

	rel := enginepaths.WorkerBranchesDirName + "/0123456789abcdef/orphan"
	tree := filepath.Join(state, filepath.FromSlash(rel))
	metaDir := enginepaths.MetaDirForBranchRoot(tree)
	testutil.FailErr(t, "mkdir leftover tree", os.MkdirAll(tree, 0o755))
	testutil.FailErr(t, "mkdir leftover meta", os.MkdirAll(metaDir, 0o755))
	filePath := filepath.Join(tree, "keep.txt")
	statePath := filepath.Join(metaDir, enginepaths.WorkerRecord.Name())
	damagedBytes := []byte("{damaged-json")
	fileBytes := []byte("untouched-bytes\n")
	testutil.FailErr(t, "write leftover file", os.WriteFile(filePath, fileBytes, 0o644))
	testutil.FailErr(t, "write damaged layout", os.WriteFile(statePath, damagedBytes, 0o600))

	opts := backup.CreateOpts{ConfigDir: state, DBPath: dbPath, SQLDB: database, AppVersion: "1.0.0", SchemaUserVersion: db.SchemaVersion}
	plan, err := db.PlanUpgrade(ctx, database)
	testutil.FailErr(t, "plan upgrade", err)
	testutil.FailErr(t, "capture recovery with leftover damaged layout", backup.CaptureUpgradeRecovery(ctx, opts, plan, "1.0.1"))

	// Mutate live files, then restore from the pre-upgrade recovery copy and verify bytes are unchanged.
	testutil.FailErr(t, "overwrite leftover file", os.WriteFile(filePath, []byte("mutated"), 0o644))
	testutil.FailErr(t, "overwrite damaged layout", os.WriteFile(statePath, []byte("other"), 0o600))
	_, err = backup.StageLatestUpgradeRecovery(ctx, backup.StageOpts{ConfigDir: state, DBPath: dbPath, SQLDB: database, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage recovery with leftover damaged layout", err)
	testutil.FailErr(t, "close db", database.Close())
	testutil.FailErr(t, "apply recovery with leftover damaged layout", backup.ApplyPending(ctx, state))

	gotFile, err := os.ReadFile(filePath)
	testutil.FailErr(t, "read restored leftover file", err)
	if !bytes.Equal(gotFile, fileBytes) {
		t.Fatalf("restored leftover file = %q, want %q", gotFile, fileBytes)
	}
	gotState, err := os.ReadFile(statePath)
	testutil.FailErr(t, "read restored damaged layout", err)
	if !bytes.Equal(gotState, damagedBytes) {
		t.Fatalf("restored damaged layout = %q, want %q", gotState, damagedBytes)
	}

	// Once a worker job references that folder, the same damaged record must be refused.
	reopened := testdbfixture.OpenPath(t, dbPath)
	_, err = reopened.ExecContext(ctx, `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at)
		VALUES('orphan',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID, rel)
	testutil.FailErr(t, "bind orphan job", err)
	if err := backup.ValidateLiveReferences(ctx, reopened, state); !errors.Is(err, backup.ErrInvalid) {
		t.Fatalf("ValidateLiveReferences with damaged job layout err = %v, want ErrInvalid", err)
	}
	opts2 := backup.CreateOpts{ConfigDir: state, DBPath: dbPath, SQLDB: reopened, AppVersion: "1.0.0", SchemaUserVersion: db.SchemaVersion}
	plan2, err := db.PlanUpgrade(ctx, reopened)
	testutil.FailErr(t, "plan second upgrade", err)
	if err := backup.CaptureUpgradeRecovery(ctx, opts2, plan2, "1.0.2"); !errors.Is(err, backup.ErrInvalid) {
		t.Fatalf("CaptureUpgradeRecovery with damaged job layout err = %v, want ErrInvalid", err)
	}
}

func TestDirectRecoveryCopyPreservesWorkerLinks(t *testing.T) {
	ctx := t.Context()
	project := t.TempDir()
	testutil.FailErr(t, "write target", os.WriteFile(filepath.Join(project, "a.txt"), []byte("base\n"), 0o644))
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(project, "sub"), 0o755))
	testutil.FailErr(t, "mkdir venv", os.MkdirAll(filepath.Join(project, ".venv", "bin"), 0o755))
	testutil.FailErr(t, "rel link", os.Symlink("../a.txt", filepath.Join(project, "sub", "rel_in")))
	testutil.FailErr(t, "outside abs link", os.Symlink("/usr/bin/python3", filepath.Join(project, ".venv", "bin", "python")))
	testutil.FailErr(t, "outside rel link", os.Symlink("../../../../outside-target", filepath.Join(project, "sub", "rel_out")))
	testutil.FailErr(t, "dangling link", os.Symlink("nowhere.txt", filepath.Join(project, "dangling")))

	database := testdbfixture.Open(t, "store.db")
	state := testbaseline.DataDir(t, database)
	dbPath := filepath.Join(state, "store.db")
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

	// Add an inside absolute link pointing into the worker's own working tree.
	absInsideTarget := filepath.Join(b.Root, "a.txt")
	testutil.FailErr(t, "inside abs link", os.Symlink(absInsideTarget, filepath.Join(b.Root, "sub", "abs_in")))

	wantLinks := map[string]string{
		"sub/abs_in":       "../a.txt",
		"sub/rel_in":       "../a.txt",
		".venv/bin/python": "/usr/bin/python3",
		"sub/rel_out":      "../../../../outside-target",
		"dangling":         "nowhere.txt",
	}

	opts := backup.CreateOpts{ConfigDir: state, DBPath: dbPath, SQLDB: database, AppVersion: "1.0.0", SchemaUserVersion: db.SchemaVersion}

	// Take a direct pre-upgrade recovery copy without any ordinary backup before it.
	plan, err := db.PlanUpgrade(ctx, database)
	testutil.FailErr(t, "plan upgrade", err)
	testutil.FailErr(t, "direct recovery capture", backup.CaptureUpgradeRecovery(ctx, opts, plan, "1.0.1"))

	// Stage the direct recovery copy before mutating or closing the live store.
	_, err = backup.StageLatestUpgradeRecovery(ctx, backup.StageOpts{ConfigDir: state, DBPath: dbPath, SQLDB: database, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage direct recovery", err)

	// Also take an ordinary backup to verify outside links do not stop it either.
	archive := filepath.Join(t.TempDir(), "backup.zip")
	_, err = backup.Create(ctx, opts, archive)
	testutil.FailErr(t, "ordinary backup", err)

	// Restore from the direct recovery copy and compare every link.
	for name := range wantLinks {
		testutil.FailErr(t, "remove live "+name, os.Remove(filepath.Join(b.Root, filepath.FromSlash(name))))
	}
	testutil.FailErr(t, "close db", database.Close())
	testutil.FailErr(t, "apply direct recovery", backup.ApplyPending(ctx, state))

	restoredTree := filepath.Join(state, filepath.FromSlash(rel))
	for name, want := range wantLinks {
		got, err := os.Readlink(filepath.Join(restoredTree, filepath.FromSlash(name)))
		testutil.FailErr(t, "readlink recovery "+name, err)
		if got != want {
			t.Errorf("recovery restored %s -> %q, want %q", name, got, want)
		}
	}

	// Restore from the ordinary backup into a fresh directory and compare every link.
	fresh := t.TempDir()
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: fresh, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage ordinary backup", err)
	testutil.FailErr(t, "apply ordinary backup", backup.ApplyPending(ctx, fresh))

	freshTree := filepath.Join(fresh, filepath.FromSlash(rel))
	for name, want := range wantLinks {
		got, err := os.Readlink(filepath.Join(freshTree, filepath.FromSlash(name)))
		testutil.FailErr(t, "readlink archive "+name, err)
		if got != want {
			t.Errorf("archive restored %s -> %q, want %q", name, got, want)
		}
	}
}
