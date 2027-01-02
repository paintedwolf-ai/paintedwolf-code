// Package testbaseline creates worker baseline fixtures through the capture path.
package testbaseline

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// Folders supplies an isolated installation for a standalone branch without a job store.
func Folders(t testing.TB, branch string) api.WorkerFolders {
	t.Helper()
	return api.WorkerFolders{WorkspaceStateRoot: t.TempDir(), WorkspaceRoot: branch}
}

// BranchWithBaseline is Folders for a branch that began from a recorded baseline.
func BranchWithBaseline(t testing.TB, branch, baseline string) api.WorkerFolders {
	t.Helper()
	folders := Folders(t, branch)
	folders.WorkspaceBaselinePath = baseline
	return folders
}

func Capture(t testing.TB, rootID, dir string) string {
	t.Helper()
	return CaptureRoots(t, dir, []projectroot.RootRef{{ID: rootID, Path: dir, IsPrimary: true}})
}

// CaptureRoots records what every root of a branch holds before its worker writes.
func CaptureRoots(t testing.TB, branch string, roots []projectroot.RootRef) string {
	t.Helper()
	root := t.TempDir()
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	path, err := store.Capture(t.Context(), "fixture", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture workspace baseline", err)
	return path
}

type File struct {
	MtimeNano int64
	Content   string
}

func FromFiles(t testing.TB, rootID string, files map[string]File) string {
	t.Helper()
	root := t.TempDir()
	for path, file := range files {
		abs := filepath.Join(root, filepath.FromSlash(path))
		testutil.FailErr(t, "create baseline fixture directory", os.MkdirAll(filepath.Dir(abs), 0o700))
		content := file.Content
		testutil.FailErr(t, "write baseline fixture", os.WriteFile(abs, []byte(content), 0o600))
		if file.MtimeNano != 0 {
			timestamp := time.Unix(0, file.MtimeNano)
			testutil.FailErr(t, "set baseline fixture time", os.Chtimes(abs, timestamp, timestamp))
		}
	}
	return Capture(t, rootID, root)
}

func Durable(t testing.TB, rootID string, database db.Handle, jobID, dir string) string {
	t.Helper()
	root := DataDir(t, database)
	store := workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines"))
	path, err := store.Capture(t.Context(), jobID, workspacebaseline.Branch([]projectroot.RootRef{{ID: rootID, Path: dir, IsPrimary: true}}, dir))
	testutil.FailErr(t, "capture durable baseline", err)
	return path
}

// DataDir resolves a fixture's installation root from its active database.
func DataDir(t testing.TB, database db.DBTX) string {
	t.Helper()
	root := db.DataDir(database)
	if root == "" {
		t.Fatal("fixture store has no data directory")
	}
	return root
}

// RecordBranch writes the topology that inspection reloads after capture.
func RecordBranch(t testing.TB, rootID, project, branch string) {
	t.Helper()
	RecordRoots(t, branch, []projectroot.RootRef{{ID: rootID, Label: "root", Path: project, IsPrimary: true}})
}

// RecordRoots records the topology of a completed worker folder.
func RecordRoots(t testing.TB, branch string, roots []projectroot.RootRef) {
	t.Helper()
	var meta []workspace.JobMetaRoot
	for _, root := range roots {
		meta = append(meta, workspace.JobMetaRoot{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: root.IsPrimary})
	}
	testutil.FailErr(t, "record branch topology", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{SnapshotComplete: true, Roots: meta}))
}

// SettledPreparation represents an interrupted start after runtime recovery.
func SettledPreparation(t testing.TB, project, branch string) {
	t.Helper()
	id, err := fspath.EntryIdentity(branch)
	testutil.FailErr(t, "preparation directory", err)
	testutil.FailErr(t, "record preparation", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		Preparing: id, Settled: true, Roots: []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: project, IsPrimary: true}},
	}))
}
