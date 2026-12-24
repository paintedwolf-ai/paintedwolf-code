package survey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// selectionFiles has one file of each kind that a listing takes or leaves out.
var selectionFiles = []struct {
	path, text string
	listed     bool
}{
	{"src/app.py", "def app(): pass\n", true},
	{"bin/deploy", "#!/bin/bash\ndeploy() { :; }\n", true},
	{"bin/tool.in", "#!/usr/bin/env python3\ndef tool(): pass\n", true},
	{".github/scripts/release.py", "def release(): pass\n", false},
	{"src/.local.py", "def local(): pass\n", false},
	{".github/run", "#!/bin/bash\nrun() { :; }\n", false},
	{"gen/api.py", "def api(): pass\n", false},
	{"src/made.py", "def made(): pass\n", false},
	{"bin/script", "def script():\n    return 1\n", false},
	{"bin/notes", "nothing to see\n", false},
}

// A file that a query names is answered with the language its outline has,
// whatever a listing leaves out and whatever was asked before.
func TestNamedFilesHaveTheLanguageOfTheirOutline(t *testing.T) {
	for _, origin := range []string{"disk", "draft"} {
		t.Run(origin, func(t *testing.T) {
			root := t.TempDir()
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
			tc.Source.EditorDocuments = docs
			writeSurveyFixtureFile(t, root, ".gitignore", []byte("gen/\nmade.py\n"))
			var listed []string
			for _, f := range selectionFiles {
				if origin == "disk" {
					writeSurveyFixtureFile(t, root, f.path, []byte(f.text))
				} else {
					docs.drafts[f.path] = tools.EditorDocumentText{ID: f.path, Path: f.path, RootID: "r1", Revision: 1, Text: f.text, Dirty: true, Absent: true}
				}
				if f.listed {
					listed = append(listed, f.path)
				}
			}
			slices.Sort(listed)
			v, _, _ := scopedSource(t, root, tc)
			defer v.Close()
			list := func() {
				t.Helper()
				files, err := v.Files(t.Context(), graph.ReadsPath)
				testutil.FailErr(t, "list", err)
				if got := sortedFilePaths(files); !slices.Equal(got, listed) {
					t.Fatalf("listing = %v, want %v", got, listed)
				}
			}
			for _, earlier := range []string{"nothing", "a listing"} {
				for _, f := range selectionFiles {
					v.Close()
					if earlier != "nothing" {
						list()
					}
					want := fileoutline.AnalyzeText(t.Context(), f.path, []byte(f.text)).Language
					exact, err := v.FilesAt(t.Context(), graph.ReadsPath, f.path)
					testutil.FailErr(t, "name "+f.path, err)
					if len(exact) != 1 || exact[0].Path != f.path || exact[0].Lang != want {
						t.Errorf("after %s: %s = %+v, want language %q", earlier, f.path, exact, want)
					}
					under, err := v.FilesUnder(t.Context(), graph.ReadsPath, f.path)
					testutil.FailErr(t, "prefix "+f.path, err)
					if !slices.Equal(under, exact) {
						t.Errorf("after %s: prefix %s = %+v, want %+v", earlier, f.path, under, exact)
					}
					list()
				}
			}
			for prefix, want := range map[string][]string{
				".github/": {".github/run", ".github/scripts/release.py"},
				"gen/":     {"gen/api.py"},
				"src/":     {"src/app.py"},
				"bin/":     {"bin/deploy", "bin/tool.in"},
			} {
				files, err := v.FilesUnder(t.Context(), graph.ReadsPath, prefix)
				testutil.FailErr(t, "prefix "+prefix, err)
				if got := sortedFilePaths(files); !slices.Equal(got, want) {
					t.Errorf("under %s = %v, want %v", prefix, got, want)
				}
			}
		})
	}
}

// Nothing a query names is left out without a word: it is analyzed, or the
// answer says why it is incomplete.
func TestNamedFilesAreNeverLeftOutSilently(t *testing.T) {
	root := t.TempDir()
	for _, f := range selectionFiles {
		writeSurveyFixtureFile(t, root, f.path, []byte(f.text))
	}
	testutil.FailErr(t, "link", os.Symlink("app.py", filepath.Join(root, "src", "link.py")))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	names := []string{"src/link.py"}
	for _, f := range selectionFiles {
		names = append(names, f.path)
	}
	for _, name := range names {
		_, src, _ := scopedSource(t, root, tc)
		got, err := src.LoadPrefix(t.Context(), []string{"definitions", "coverage", "diagnostics"}, name)
		testutil.FailErr(t, "load "+name, err)
		if len(got.Tables["definitions"]) == 0 && len(got.Tables["diagnostics"]) == 0 {
			t.Errorf("%s: no definitions and no reason: %v", name, got.Tables)
		}
	}
}

// Both sides of a comparison take the same files.
func TestHistoryListsWhatTheProjectLists(t *testing.T) {
	root := t.TempDir()
	for _, f := range selectionFiles {
		writeSurveyFixtureFile(t, root, f.path, []byte(f.text))
	}
	writeSurveyFixtureFile(t, root, "logo.bin", make([]byte, graph.MaxFileBytes+1))
	gittest.InitCommit(t, root, "base")
	writeSurveyFixtureFile(t, root, ".gitignore", []byte("gen/\nmade.py\n"))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	live, err := v.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list", err)
	base, err := v.Base(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "open base", err)
	committed, err := base.Files(t.Context(), graph.ReadsPath)
	testutil.FailErr(t, "list base", err)
	if !slices.Equal(sortGraphFiles(committed), sortGraphFiles(live)) || len(live) == 0 {
		t.Errorf("base lists %+v\nproject lists %+v", committed, live)
	}
}

// A path that may not be read is reported alike whether or not it exists.
func TestRefusedPathsDoNotTellWhetherTheyExist(t *testing.T) {
	root := t.TempDir()
	writeSurveyFixtureFile(t, root, "private/there.py", []byte("x = 1\n"))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	v.Scope.Filter = func(name string, _ bool) bool { return name != "private" && !strings.HasPrefix(name, "private/") }
	answer := func(name string) string {
		exact, exactErr := v.FilesAt(t.Context(), graph.ReadsPath, name)
		under, underErr := v.FilesUnder(t.Context(), graph.ReadsPath, name)
		return fmt.Sprint(exact, errors.Is(exactErr, graph.ErrInventoryPartial), under, errors.Is(underErr, graph.ErrInventoryPartial))
	}
	if there, absent := answer("private/there.py"), answer("private/absent.py"); there != absent || there != "[] true [] true" {
		t.Errorf("existing: %s, absent: %s", there, absent)
	}
}
