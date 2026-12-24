package project

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type listedProjects struct {
	projects []Project
	err      error
}

func (l listedProjects) List(context.Context) ([]Project, error) { return l.projects, l.err }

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
			list := listedProjects{projects: []Project{projectWithRoots("a", other), projectWithRoots("b", "", stored)}}
			for _, asked := range spellings {
				attached, err := RootAttached(t.Context(), list, asked)
				testutil.FailErr(t, "ask", err)
				if !attached {
					t.Errorf("%s folder stored as %q is not attached as %q", state, stored, asked)
				}
			}
			for _, asked := range []string{base, filepath.Dir(folder), filepath.Join(folder, "below")} {
				attached, err := RootAttached(t.Context(), list, asked)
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

	unreadable := errors.New("registry closed")
	if _, err := RootAttached(t.Context(), listedProjects{err: unreadable}, folder); !errors.Is(err, unreadable) {
		t.Fatalf("unreadable registry was answered with %v", err)
	}
}
