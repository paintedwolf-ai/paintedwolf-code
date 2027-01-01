package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// After an engine stop the reviewed changes of a program are finished at the
// file that was reviewed. A link that leads into a credential folder since then
// leads to a file that nobody answered for.
func TestRecordedPythonChangesKeepTheirFile(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(dir, ".ssh"), 0o700))
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, ".ssh", "config"), []byte("alpha\n"), 0o600))
	testutil.FailErr(t, "link into the folder", os.Symlink(".ssh", filepath.Join(dir, "plain")))
	var tc tools.ToolContext
	tc.Source.ActiveRootID = "r"
	tc.Source.Roots = []projectroot.RootRef{{ID: "r", Label: "root", Path: dir, IsPrimary: true}}
	admits := func(protected *pythonProtectedPaths, path string) bool {
		roots, _ := buildPythonRoots(t.Context(), nil, tc, projectpaths.BuildPythonLayout(tc, false), protected)
		return roots[0].AdmitPath(t.Context(), path, pythondocuments.PathWrite, false) == nil
	}
	recorded := func() *pythonProtectedPaths { return &pythonProtectedPaths{recorded: true} }
	if !admits(recorded(), ".ssh/config") || !admits(recorded(), "notes.txt") {
		t.Error("a reviewed change is not finished after an engine stop")
	}
	if admits(recorded(), "plain/config") {
		t.Error("a link opened a credential file that nobody answered for")
	}
	if admits(newPythonProtectedPaths(tc), ".ssh/config") {
		t.Error("a change nobody reviewed was admitted")
	}
	answered := newPythonProtectedPaths(tc)
	answered.review(filepath.Join(dir, ".ssh", "config"))
	if !admits(answered, ".ssh/config") || admits(answered, ".ssh/other") {
		t.Error("an answer opens another file than the one it names")
	}
}
