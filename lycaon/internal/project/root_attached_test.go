package project

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootAttachedKnowsAFolderByEverySpelling(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder, link, other := filepath.Join(base, "parent", "folder"), filepath.Join(base, "link"), filepath.Join(base, "other")
	testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o700))
	testutil.FailErr(t, "create other", os.Mkdir(other, 0o700))
	testutil.FailErr(t, "link parent", os.Symlink(filepath.Dir(folder), link))
	spellings := []string{folder, folder + "/", " " + folder, filepath.Join(link, "folder")}

	check := func(state string) {
		t.Helper()
		for _, stored := range spellings {
			list := []Project{projectWithRoots("a", other), projectWithRoots("b", "", stored)}
			for _, asked := range spellings {
				attached, err := RootAttached(list, asked)
				testutil.FailErr(t, "ask", err)
				if !attached {
					t.Errorf("%s folder stored as %q is not attached as %q", state, stored, asked)
				}
				sameText := (stored == spellings[3]) == (asked == spellings[3])
				if PathAttached(list, asked) != sameText {
					t.Errorf("path %q against stored %q: want %v", asked, stored, sameText)
				}
			}
			for _, asked := range []string{base, filepath.Dir(folder), filepath.Join(folder, "below")} {
				attached, err := RootAttached(list, asked)
				testutil.FailErr(t, "ask", err)
				if attached {
					t.Errorf("%q counts as attached, but only %q is", asked, stored)
				}
			}
		}
	}
	check("present")
	testutil.FailErr(t, "remove folder", os.Remove(folder))
	check("missing")
}

// A root that cannot be followed may name any folder. It hides neither a root
// that does name the folder nor the fact that the answer is unknown.
func TestAnUnresolvedRootLeavesTheAnswerOpen(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder, link, loop := filepath.Join(base, "folder"), filepath.Join(base, "link"), filepath.Join(base, "loop")
	testutil.FailErr(t, "create folder", os.Mkdir(folder, 0o700))
	testutil.FailErr(t, "link folder", os.Symlink(folder, link))
	testutil.FailErr(t, "link a loop", os.Symlink(loop, loop))
	lost := filepath.Join(loop, "root")

	for name, tc := range map[string]struct {
		roots    []string
		asked    string
		attached bool
		unknown  bool
	}{
		"only root unresolved":         {[]string{lost}, folder, false, true},
		"named after an unresolved":    {[]string{lost, folder}, link, true, false},
		"named before an unresolved":   {[]string{link, lost}, folder, true, false},
		"asked by the unresolved path": {[]string{lost}, lost, true, false},
		"asked path unresolved":        {[]string{folder}, lost, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			attached, err := RootAttached([]Project{projectWithRoots("p", tc.roots...)}, tc.asked)
			if attached != tc.attached || errors.Is(err, ErrRootUnresolved) != tc.unknown || (err != nil) != tc.unknown {
				t.Fatalf("attached = %v, err = %v; want %v, unknown %v", attached, err, tc.attached, tc.unknown)
			}
		})
	}
}
