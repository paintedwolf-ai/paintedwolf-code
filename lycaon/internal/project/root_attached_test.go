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

// A denied root may name any folder: it hides a no, never a yes.
func TestDeniedRootLeavesAttachmentUnknown(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder, link, file := filepath.Join(base, "folder"), filepath.Join(base, "link"), filepath.Join(base, "file")
	testutil.FailErr(t, "create folder", os.Mkdir(folder, 0o700))
	testutil.FailErr(t, "link folder", os.Symlink(folder, link))
	testutil.FailErr(t, "create file", os.WriteFile(file, nil, 0o600))
	// Nothing resolves below a file, whoever asks.
	denied := filepath.Join(file, "root")

	for _, tc := range []struct {
		name           string
		roots          []string
		asked          string
		want, answered bool
	}{
		{"another root is denied", []string{denied}, folder, false, false},
		{"found after a denied root", []string{denied, link}, folder, true, true},
		{"found before a denied root", []string{link, denied}, folder, true, true},
		{"the denied root itself", []string{denied}, denied, true, true},
		{"asked for a denied folder", []string{folder}, denied, false, false},
		{"asked for a denied folder without roots", nil, denied, false, true},
	} {
		attached, err := HasFolder([]Project{projectWithRoots("p", tc.roots...)}, tc.asked)
		if attached != tc.want || (err == nil) != tc.answered || err != nil && !errors.Is(err, ErrFolderUnknown) {
			t.Errorf("%s: attached = %v, err = %v", tc.name, attached, err)
		}
	}
}

func TestHasFolderFollowsSymlinksBeforeDotDot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	realChild := filepath.Join(base, "real", "child")
	realSibling := filepath.Join(base, "real", "sibling")
	lexicalSibling := filepath.Join(base, "sibling")
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "mkdir realChild", os.MkdirAll(realChild, 0o700))
	testutil.FailErr(t, "mkdir realSibling", os.MkdirAll(realSibling, 0o700))
	testutil.FailErr(t, "mkdir lexicalSibling", os.MkdirAll(lexicalSibling, 0o700))
	testutil.FailErr(t, "symlink", os.Symlink(realChild, link))

	// Construct the path without filepath.Join so ".." is preserved verbatim.
	asked := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "sibling"
	attachedReal, err := HasFolder([]Project{projectWithRoots("p", realSibling)}, asked)
	testutil.FailErr(t, "HasFolder realSibling", err)
	if !attachedReal {
		t.Fatalf("HasFolder(%q, %q) = false, want true (symlink must be followed before '..')", realSibling, asked)
	}
	attachedLexical, err := HasFolder([]Project{projectWithRoots("p", lexicalSibling)}, asked)
	testutil.FailErr(t, "HasFolder lexicalSibling", err)
	if attachedLexical {
		t.Fatalf("HasFolder(%q, %q) = true, want false (lexical '..' must not bypass symlink)", lexicalSibling, asked)
	}
}
