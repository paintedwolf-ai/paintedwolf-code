package pathrule_test

import (
	"os"
	"path/filepath"
	"strings"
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

// Outside every folder a bare name holds at any depth of the path, and a
// pattern that reads from a folder holds for nothing.
func TestAPatternOutsideEveryFolder(t *testing.T) {
	project := t.TempDir()
	folders := []pathrule.Folder{{ID: "primary", Project: project, Here: project, Primary: true}}
	for _, tc := range []struct {
		pattern, path string
		folder, want  bool
	}{
		{"secrets", "/outside/secrets", false, true},
		{"secrets", "/outside/secrets/below/key", false, true},
		{"secrets", "/outside/secrets", true, true},
		{"secrets", "/outside/other", true, false},
		{"./*", "/outside", true, false},
		{"./**", "/outside", true, false},
		{"./**", "/outside/file", false, false},
		{"**", "/outside", true, true},
		{"/outside/**", "/outside", true, true},
	} {
		bound := pathrule.Bind(pathrule.For(tc.pattern, folders))
		covers := bound.Covers
		if tc.folder {
			covers = bound.CoversFolder
		}
		if got := covers(tc.path); got != tc.want {
			t.Errorf("%s covers %s (folder %v) = %v, want %v", tc.pattern, tc.path, tc.folder, got, tc.want)
		}
	}
}

// An operation on a folder reaches every file in it, so the folder is covered
// whenever any new file there would be.
func TestAFolderIsCoveredLikeAnyFileInIt(t *testing.T) {
	root := t.TempDir()
	folders := []pathrule.Folder{{ID: "primary", Label: "app", Project: root, Here: root, Primary: true}}
	covered := 0
	for _, pattern := range []string{"secrets", "data/secrets", "data/secrets/**", "data/secrets/*", "data/**", "**/secrets/**", "@app/data/secrets/**",
		root + "/data/secrets/**", "*.pem", "data/secrets/*.pem", "data/secrets/key.pem", "**"} {
		bound := pathrule.Bind(pathrule.For(pattern, folders))
		for _, rel := range []string{".", "data", "data/secrets", "data/secrets/below", "other"} {
			folder := filepath.Join(root, rel)
			want := bound.Covers(filepath.Join(folder, "unforeseen"))
			if got := bound.CoversFolder(folder); got != want {
				t.Errorf("%s: folder %s covered = %v, a new file in it = %v", pattern, rel, got, want)
			}
			if want {
				covered++
			}
		}
	}
	if covered == 0 {
		t.Fatal("no pattern covered any folder")
	}
}

// A rule of one attached folder holds in that folder and its copy alone. Names
// count from the folder, whatever it and the folders above it are called.
func TestARuleOfOneFolderHoldsThere(t *testing.T) {
	base := filepath.Join(fspath.CanonicalPath(t.TempDir()), "private")
	first, second, copied := filepath.Join(base, "first"), filepath.Join(base, "second"), filepath.Join(base, "copy")
	own := pathrule.Folder{ID: "second", Label: "lib", Project: second, Here: copied}
	folders := []pathrule.Folder{{ID: "first", Label: "app", Project: first, Here: first, Primary: true}, own}
	for _, tc := range []struct {
		rules                 []pathrule.Rule
		first, second, beside bool
	}{
		{pathrule.In("keys/**", folders, 1), false, true, false},
		{pathrule.In("keys", folders, 1), false, true, false},
		{pathrule.In("private", folders, 1), false, false, false},
		{pathrule.For("keys/**", folders), true, true, false},
		{pathrule.For("keys", folders), true, true, true},
		{pathrule.For("private", folders), false, false, true},
		{pathrule.For("@lib/keys/**", folders), false, true, false},
		{pathrule.For("@other/keys/**", folders), false, false, false},
	} {
		bound := pathrule.Bind(tc.rules)
		for place, want := range map[string]bool{
			filepath.Join(first, "keys", "a"): tc.first, filepath.Join(second, "keys", "a"): tc.second,
			filepath.Join(copied, "keys", "a"): tc.second, filepath.Join(base, "beside", "keys", "a"): tc.beside,
		} {
			if got := bound.Covers(place); got != want {
				t.Errorf("%+v covers %s = %v, want %v", tc.rules, place, got, want)
			}
		}
	}
}

// One file has one answer in the chat and in a worker's copy, whichever attached
// folder's rule names it, and a name inside an attached folder counts also where
// it is an attached folder itself.
func TestARuleReachesTheOtherFoldersOfACall(t *testing.T) {
	base := fspath.CanonicalPath(t.TempDir())
	app, lib := filepath.Join(base, "app"), filepath.Join(base, "lib")
	inner := filepath.Join(app, "secrets")
	for name, tc := range map[string]struct {
		pattern  string
		attached []string
		of       int // The folder whose rule it is, or -1 for a device rule.
		file     string
		want     bool
	}{
		"absolute":                     {filepath.Join(app, "keys"), []string{app, lib}, 1, filepath.Join(app, "keys", "a"), true},
		"absolute, another file":       {filepath.Join(app, "keys"), []string{app, lib}, 1, filepath.Join(app, "other"), false},
		"beside the folder":            {"../app/keys", []string{app, lib}, 1, filepath.Join(app, "keys", "a"), true},
		"out of the folder and back":   {"../lib/keys", []string{app, lib}, 1, filepath.Join(lib, "keys", "a"), true},
		"own files only":               {"keys/**", []string{app, lib}, 1, filepath.Join(app, "keys", "a"), false},
		"outer rule, inner folder":     {"secrets/**", []string{app, inner}, 0, filepath.Join(inner, "a"), true},
		"bare name, both attached":     {"secrets", []string{app, inner}, -1, filepath.Join(inner, "a"), true},
		"bare name, inner first":       {"secrets", []string{inner, app}, -1, filepath.Join(inner, "a"), true},
		"bare name, deeper folder":     {"secrets", []string{app, filepath.Join(inner, "deep")}, -1, filepath.Join(inner, "deep", "a"), true},
		"bare name, inner folder only": {"secrets", []string{inner}, -1, filepath.Join(inner, "a"), false},
		"bare name of the outer":       {"app", []string{app, inner}, -1, filepath.Join(inner, "a"), false},
	} {
		for _, copied := range []bool{false, true} {
			var folders []pathrule.Folder
			file := tc.file
			for i, project := range tc.attached {
				folder := pathrule.Folder{ID: project, Project: project, Here: project, Primary: i == 0}
				if copied {
					folder.Here = filepath.Join(base, "copies", string(rune('a'+i)))
				}
				folders = append(folders, folder)
			}
			if copied { // The file's own copy is in the innermost folder.
				own := 0
				for i, folder := range folders {
					if _, in := strings.CutPrefix(tc.file, folder.Project+"/"); in && (len(folder.Project) > len(folders[own].Project) || !strings.HasPrefix(tc.file, folders[own].Project+"/")) {
						own = i
					}
				}
				file = folders[own].Here + strings.TrimPrefix(tc.file, folders[own].Project)
			}
			rules := pathrule.For(tc.pattern, folders)
			if tc.of >= 0 {
				rules = pathrule.In(tc.pattern, folders, tc.of)
			}
			if got := pathrule.Bind(rules).Covers(file); got != tc.want {
				t.Errorf("%s: %s covers %s (copy %v) = %v, want %v", name, tc.pattern, file, copied, got, tc.want)
			}
		}
	}
}
