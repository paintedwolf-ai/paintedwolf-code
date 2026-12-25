package pathreads

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAPathBelowAFileIsFollowed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	file := filepath.Join(root, "test_a.py")
	testutil.FailErr(t, "write file", os.WriteFile(file, nil, 0o600))
	testutil.FailErr(t, "link it", os.Symlink("test_a.py", filepath.Join(root, "link")))
	var s Set
	testutil.FailErr(t, "record", Observer(s.Add).Entry(filepath.Join(root, "link", "conftest.py")))
	if !s.Complete() || !s.Written(filepath.Join(file, "conftest.py")) || !s.Replaced(file) || !s.Replaced(filepath.Join(root, "link")) {
		t.Error("the path below a file, that file or the link to it is not followed")
	}
}

func TestSetRecognizesWhatCanChangeAResult(t *testing.T) {
	var s Set
	for path, kind := range map[string]Kind{"/p/src/a.go": Entry, "/p/missing/config": Entry, "/p/docs": Listing} {
		testutil.FailErr(t, "record "+path, s.Add(kind, path))
	}
	for path, want := range map[string]struct{ written, replaced bool }{
		"/p/src/a.go":        {true, true},
		"/p/src/b.go":        {false, false},
		"/p/src":             {false, true},
		"/p/missing":         {false, true},
		"/p/missing/config":  {true, true},
		"/p/docs":            {false, true},
		"/p/docs/new.md":     {false, true},
		"/p/docs/sub/new.md": {false, false},
		"/p/docsother":       {false, false},
	} {
		if written, replaced := s.Written(path), s.Replaced(path); written != want.written || replaced != want.replaced {
			t.Errorf("%s: written %t, replaced %t; want %+v", path, written, replaced, want)
		}
	}
	if !s.Complete() {
		t.Error("a set of known paths is not complete")
	}
	Observer(s.Add).Repository()
	if !s.Repository() || !s.Complete() {
		t.Error("the repository's state is not recorded as something that is followed")
	}
	Observer(s.Add).Unfollowed()
	if s.Complete() {
		t.Error("a set with something that is not followed is complete")
	}
}
