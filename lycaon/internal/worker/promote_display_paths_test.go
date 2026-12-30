package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromotePreservesEscapedPrimaryRootNames(t *testing.T) {
	primary, secondary, branch := t.TempDir(), t.TempDir(), t.TempDir()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: primary, IsPrimary: true}, {ID: "s", Label: "library", Path: secondary}}
	primaryBranch, err := projectroot.BranchDirForID("p")
	testutil.FailErr(t, "primary branch directory", err)
	secondaryBranch, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "secondary branch directory", err)
	for path, content := range map[string]string{
		filepath.Join(primary, "@library/file.txt"):               "primary literal",
		filepath.Join(secondary, "file.txt"):                      "secondary",
		filepath.Join(branch, primaryBranch, "@library/file.txt"): "literal branch",
		filepath.Join(branch, secondaryBranch, "file.txt"):        "secondary branch",
	} {
		testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(path), 0700))
		testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte(content), 0600))
	}
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceRootID: "p"}
	testbaseline.RecordRoots(t, task.WorkspaceRoot, roots)
	promote, err := OpenPromoteResult(t.Context(), task, roots)
	testutil.FailErr(t, "open worker result", err)
	for _, tc := range []struct{ path, primary, branch string }{{"./@library/file.txt", "primary literal", "literal branch"}, {"@library/file.txt", "secondary", "secondary branch"}} {
		current, modified, present, err := promote.ReadPairBytes(t.Context(), tc.path)
		testutil.FailErr(t, "read rooted pair", err)
		if !present || string(current) != tc.primary || string(modified) != tc.branch {
			t.Fatalf("%s = %q/%q, present=%v", tc.path, current, modified, present)
		}
	}
	testutil.FailErr(t, "write escaped primary path", promote.writePrimaryBytes(task, "./@library/file.txt", []byte("promoted"), nil, nil))
	actual, err := os.ReadFile(filepath.Join(primary, "@library/file.txt"))
	testutil.FailErr(t, "read primary result", err)
	if string(actual) != "promoted" {
		t.Fatalf("primary = %q", actual)
	}
	testutil.FailErr(t, "delete escaped primary path", promote.dropPrimary(task, "./@library/file.txt", nil))
	testutil.FailErr(t, "roll back already absent primary", applyOriginalPromoteMutation(promote.PromoteRoots, task, promoteMutation{path: "./@library/file.txt"}, nil))
	if _, err := os.Stat(filepath.Join(primary, "@library/file.txt")); !os.IsNotExist(err) {
		t.Fatalf("primary literal still exists: %v", err)
	}
	actual, err = os.ReadFile(filepath.Join(secondary, "file.txt"))
	testutil.FailErr(t, "read secondary result", err)
	if string(actual) != "secondary" {
		t.Fatalf("secondary changed: %q", actual)
	}
}

func TestPromoteRejectsPathsOutsideRoot(t *testing.T) {
	task := &api.WorkerTask{WorkspacePath: t.TempDir(), WorkerFolders: testbaseline.Folders(t, t.TempDir())}
	testbaseline.RecordBranch(t, "primary", task.WorkspacePath, task.WorkspaceRoot)
	promote, err := OpenPromoteResult(t.Context(), task, nil)
	testutil.FailErr(t, "open worker result", err)
	for _, path := range []string{"../outside", filepath.Join(t.TempDir(), "outside"), "bad\x00name"} {
		if _, _, _, err := promote.ReadPairBytes(t.Context(), path); err == nil {
			t.Fatalf("accepted %q", path)
		}
	}
}

func TestPromoteRejectsUnknownSingleRootIdentity(t *testing.T) {
	primary, branch := t.TempDir(), t.TempDir()
	task := &api.WorkerTask{WorkspacePath: primary, WorkerFolders: testbaseline.Folders(t, branch), WorkspaceRootID: "primary"}
	testbaseline.RecordBranch(t, "primary", primary, branch)
	promote, err := OpenPromoteResult(t.Context(), task, []projectroot.RootRef{{ID: "primary", Path: primary, IsPrimary: true}})
	testutil.FailErr(t, "open worker result", err)
	for _, id := range []string{"", "other"} {
		if _, _, _, err := promote.ReadPairBytesAt(t.Context(), id, "file.txt"); err == nil {
			t.Fatalf("accepted unknown root %q", id)
		}
	}
}

func TestPromotePairsDoNotReadThroughLinks(t *testing.T) {
	for _, side := range []string{"project", "worker"} {
		for _, link := range []string{"file", "folder"} {
			t.Run(side+"/"+link, func(t *testing.T) {
				task := &api.WorkerTask{WorkspacePath: t.TempDir(), WorkerFolders: testbaseline.Folders(t, t.TempDir()), WorkspaceRootID: "primary"}
				root := task.WorkspacePath
				if side == "worker" {
					root = task.WorkspaceRoot
				}
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(root, "private"), []byte("not selected"), 0600))
				path := "visible"
				dest := "private"
				if link == "folder" {
					path = "visible/private"
					dest = "."
				}
				testutil.FailErr(t, "link", os.Symlink(dest, filepath.Join(root, "visible")))
				testbaseline.RecordBranch(t, "primary", task.WorkspacePath, task.WorkspaceRoot)
				result, err := OpenPromoteResult(t.Context(), task, []projectroot.RootRef{{ID: "primary", Path: task.WorkspacePath, IsPrimary: true}})
				testutil.FailErr(t, "open worker result", err)
				before, after, _, err := result.ReadPairBytesAt(t.Context(), "primary", path)
				if err == nil || before != nil || after != nil {
					t.Fatalf("read linked pair %q %q, error %v", before, after, err)
				}
			})
		}
	}
}
