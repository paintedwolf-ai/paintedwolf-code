package hostcontracts

import (
	"os"
	"path/filepath"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A folder that moved behind a link still belongs to its project by either
// path, also beside a project whose root cannot be resolved.
func TestMovedFolderStillOpensItsProject(t *testing.T) {
	srv, reg := contractfixture.ExtensionsScopeServer(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	oldPath, newPath, loop, other := filepath.Join(base, "old"), filepath.Join(base, "new"), filepath.Join(base, "loop"), filepath.Join(base, "other")
	for _, dir := range []string{oldPath, loop, other} {
		testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
	}
	_, err = projecttest.CreateWithRoot(t.Context(), reg, loop)
	testutil.FailErr(t, "create project beside", err)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, oldPath)
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "remove folder", os.Remove(loop))
	testutil.FailErr(t, "link a folder to itself", os.Symlink(loop, loop))
	testutil.FailErr(t, "move folder", os.Rename(oldPath, newPath))
	testutil.FailErr(t, "link its old path", os.Symlink(newPath, oldPath))

	lookup := project.ScopeLookup{Registry: reg}
	for _, path := range []string{oldPath, newPath} {
		out := contractfixture.DetectFolder(t, srv, path)
		if out.ProjectID != p.ID || len(out.Projects) != 1 || !out.Projects[0].IsSingleRoot {
			t.Errorf("%s opens %q of %+v, want project %s alone", filepath.Base(path), out.ProjectID, out.Projects, p.ID)
		}
		if id, err := events.ResolvedProjectID(t.Context(), lookup, path); err != nil || id != p.ID {
			t.Errorf("events of %s go to %q, want project %s", filepath.Base(path), id, p.ID)
		}
	}
	if out := contractfixture.DetectFolder(t, srv, other); len(out.Projects) != 0 {
		t.Errorf("a folder nobody has opens %+v", out.Projects)
	}
}
