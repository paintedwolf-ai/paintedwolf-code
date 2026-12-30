package projectroot

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBindRecordedPathNamesOneRootOrNone(t *testing.T) {
	outer := t.TempDir()
	inner := filepath.Join(outer, "inner")
	roots := []RootRef{{ID: "r-outer", Label: "outer", Path: outer, IsPrimary: true}, {ID: "r-inner", Label: "inner", Path: inner}}
	twice := append([]RootRef{{ID: "r-copy", Label: "copy", Path: inner}}, roots...)
	for name, tc := range map[string]struct {
		roots     []RootRef
		raw       string
		root, rel string
		bare      bool
	}{
		"deepest root":      {roots, filepath.Join(inner, "a.go"), "r-inner", "a.go", false},
		"two equal roots":   {twice, filepath.Join(inner, "a.go"), "", "", false},
		"root itself":       {roots, inner, "", "", false},
		"outside":           {roots, filepath.Dir(outer), "", "", false},
		"label":             {roots, "@inner/d/a.go", "r-inner", "d/a.go", false},
		"unknown label":     {roots, "@other/a.go", "", "", false},
		"label escape":      {roots, "@inner/../a.go", "", "", false},
		"bare":              {roots, "d/../a:v2.go", "", "a:v2.go", true},
		"trailing space":    {roots, "a:v2.go ", "", "a:v2.go ", true},
		"folder itself":     {roots, "d/..", "", ".", true},
		"bare escape":       {roots, "../a.go", "", "", false},
		"empty":             {roots, "", "", "", false},
		"bare with no root": {nil, "a.go", "", "a.go", true},
	} {
		root, rel, bare := BindRecordedPath(tc.roots, tc.raw)
		if root != tc.root || rel != tc.rel || bare != tc.bare {
			t.Errorf("%s: %q binds to (%q, %q, %v), want (%q, %q, %v)", name, tc.raw, root, rel, bare, tc.root, tc.rel, tc.bare)
		}
	}
}

// A held or touched path is out of reach only when its folder is known to be.
func TestAWorkersPathIsOutOfReachOnlyWithAKnownFolder(t *testing.T) {
	near, far := t.TempDir(), t.TempDir()
	roots := []RootRef{{ID: "near", Label: "near", Path: near, IsPrimary: true}, {ID: "far", Label: "far", Path: far}}
	reach := map[string]bool{"near": true}
	for folder, plain := range map[string]struct {
		root    string
		inReach bool
	}{
		"near": {"near", true}, "far": {"far", false}, "another project's": {"", false},
		// Never recorded, or removed from the project since.
		"": {"", true}, " ": {"", true},
	} {
		for raw, want := range map[string]struct {
			root, rel string
			inReach   bool
		}{
			"d/a.go":                    {plain.root, "d/a.go", plain.inReach},
			".":                         {plain.root, ".", plain.inReach},
			filepath.Join(near, "a.go"): {"near", "a.go", true},
			filepath.Join(far, "a.go"):  {"far", "a.go", false},
			"@near/a.go":                {"near", "a.go", true},
			"@far/a.go":                 {"far", "a.go", false},
			"../a.go":                   {"", "", false},
		} {
			root, rel := BindWorkerPath(roots, folder, raw)
			if inReach := WorkerPathInReach(roots, reach, folder, raw); root != want.root || rel != want.rel || inReach != want.inReach {
				t.Errorf("%q of a task in folder %q is (%q, %q), in reach %t, want (%q, %q), %t", raw, folder, root, rel, inReach, want.root, want.rel, want.inReach)
			}
		}
	}
}

func TestDisplayMergedFilesNamesTheChangedLinkAndItsTargetSeparately(t *testing.T) {
	outer, other := t.TempDir(), t.TempDir()
	inner := filepath.Join(outer, "nested")
	testutil.FailErr(t, "make nested root", os.Mkdir(inner, 0755))
	note := filepath.Join(inner, "note ")
	testutil.FailErr(t, "seed file", os.WriteFile(note, []byte("saved"), 0644))
	link := filepath.Join(outer, "link")
	testutil.FailErr(t, "link across roots", os.Symlink(note, link))
	paths := []string{note, link, filepath.Join(other, "gone")}
	roots := []RootRef{{ID: "r1", Label: "one", Path: outer, IsPrimary: true}, {ID: "r2", Label: "two", Path: inner}}
	for _, tc := range []struct {
		roots []RootRef
		want  []string
	}{
		{roots, []string{"two/note ", "one/link", filepath.ToSlash(paths[2])}},
		{roots[:1], []string{"nested/note ", "link", filepath.ToSlash(paths[2])}},
	} {
		if got := DisplayMergedFiles(tc.roots, paths); !slices.Equal(got, tc.want) {
			t.Errorf("files left in %v = %q, want %q", tc.roots, got, tc.want)
		}
	}
}
