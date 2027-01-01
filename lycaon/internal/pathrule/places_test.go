package pathrule_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

// One file has one answer, however the rule and the call spell it, in the
// project and in a worker's copy of it.
func TestAPatternCoversThePlaceHoweverItIsSpelled(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the fixture", err)
	project, worker, linked := filepath.Join(base, "project"), filepath.Join(base, "copy[1]"), filepath.Join(base, "linked")
	for _, dir := range []string{filepath.Join(project, "closed"), filepath.Join(worker, "closed")} {
		testutil.FailErr(t, "folder", os.MkdirAll(dir, 0o700))
	}
	testutil.FailErr(t, "link to the project", os.Symlink(project, linked))
	testutil.FailErr(t, "link to the folder", os.Symlink(filepath.Join(project, "closed"), filepath.Join(project, "alias")))
	folders := map[string][]pathrule.Folder{
		"chat":   {{Project: project, Here: project}},
		"worker": {{Project: project, Here: worker}},
	}
	for _, pattern := range []string{
		filepath.Join(project, "closed"), filepath.Join(project, "closed", "**"), filepath.Join(project, "clo*"),
		filepath.Join(linked, "closed"), filepath.Join(base, "**", "closed"), filepath.Join(project, "alias"),
		"closed", "closed/", "closed/key", "./closed/key", "clos[!x]d/key",
	} {
		for name, here := range map[string]string{"chat": project, "worker": worker} {
			for path, want := range map[string]bool{"closed/key": true, "open/key": false, "closer": pattern == filepath.Join(project, "clo*")} {
				if got := pathrule.Covers(pattern, folders[name], filepath.Join(here, path)); got != want {
					t.Errorf("%s: %q covers %q = %v, want %v", name, pattern, path, got, want)
				}
			}
		}
	}
	for _, path := range []string{filepath.Join(linked, "closed", "key"), filepath.Join(project, "alias", "key")} {
		if !pathrule.Covers(filepath.Join(project, "closed"), folders["chat"], path) {
			t.Errorf("the rule does not cover %s, which leads into the folder", path)
		}
	}
	if got := pathrule.Covers("closed/key", folders["chat"], filepath.Join(project, "CLOSED", "Key")); got != fspath.NamesIgnoreCase {
		t.Errorf("a rule covers a name in another case = %v, want %v as on this disk", got, fspath.NamesIgnoreCase)
	}
	if pathrule.Covers("closed/key", folders["chat"], filepath.Join(base, "elsewhere", "closed", "key")) {
		t.Error("a place in the project covers a file elsewhere")
	}
}
