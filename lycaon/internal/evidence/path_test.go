package evidence_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestNormalizeLedgerPath(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"  pkg/a.go  ", "pkg/a.go"},
		{`pkg\a.go`, "pkg/a.go"},
		{`.\src\internal\foo`, "src/internal/foo"},
		{"./pkg/a.go", "pkg/a.go"},
		{`src\internal`, "src/internal"},
	}
	for _, tc := range cases {
		if got := evidence.NormalizeLedgerPath(tc.in); got != tc.want {
			t.Fatalf("NormalizeLedgerPath(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveCitationAbsAllowsDotsInsideFilename(t *testing.T) {
	dir := t.TempDir()
	name := "notes..draft.md"
	testutil.FailErr(t, "write dotted file", os.WriteFile(filepath.Join(dir, name), []byte("draft"), 0o644))
	wantAbs, err := filepath.EvalSymlinks(filepath.Join(dir, name))
	testutil.FailErr(t, "resolve dotted file", err)
	abs, rel, ok := evidence.ResolveCitationAbs(dir, name)
	if !ok || rel != name || abs != wantAbs {
		t.Fatalf("ResolveCitationAbs = (%q, %q, %v)", abs, rel, ok)
	}
	if _, _, ok := evidence.ResolveCitationAbs(dir, "../outside"); ok {
		t.Fatal("parent traversal accepted")
	}
	if got := evidence.NormalizeResolvePath(evidence.CitationRoots{}, name); got != name {
		t.Fatalf("NormalizeResolvePath = %q want %q", got, name)
	}
}

func TestIsOpenablePath(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "src")
	testutil.FailErr(t, "MkdirAll src", os.MkdirAll(srcDir, 0o755))
	testutil.FailErr(t, "WriteFile a.go", os.WriteFile(filepath.Join(srcDir, "a.go"), []byte("package src\n"), 0o644))

	other := t.TempDir()
	otherSrc := filepath.Join(other, "lib", "b.go")
	testutil.FailErr(t, "MkdirAll lib", os.MkdirAll(filepath.Dir(otherSrc), 0o755))
	testutil.FailErr(t, "WriteFile b.go", os.WriteFile(otherSrc, []byte("package lib\n"), 0o644))
	multiRoot := evidence.CitationRoots{
		Roots: []projectroot.RootRef{
			{ID: "primary", Path: dir, IsPrimary: true},
			{ID: "other", Path: other},
		},
		ActiveRootID: "primary",
		ProjectDir:   dir,
	}

	cases := []struct {
		name      string
		roots     evidence.CitationRoots
		pathQuery string
		want      *bool
	}{
		{name: "empty roots", roots: evidence.CitationRoots{}, pathQuery: "src/a.go", want: nil},
		{name: "empty path", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: "  ", want: nil},
		{name: "regular file", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: "src/a.go", want: boolPtr(true)},
		{name: "windows separators", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: `src\a.go`, want: boolPtr(true)},
		{name: "directory", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: "src", want: boolPtr(false)},
		{name: "missing path", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: "src/missing.go", want: boolPtr(false)},
		{name: "outside jail", roots: evidence.CitationRoots{ProjectDir: dir}, pathQuery: "../etc/passwd", want: boolPtr(false)},
		{name: "file under non-primary root", roots: multiRoot, pathQuery: "lib/b.go", want: boolPtr(true)},
		{name: "absent from every root", roots: multiRoot, pathQuery: "nope.go", want: boolPtr(false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evidence.IsOpenablePath(tc.roots, tc.pathQuery)
			if !sameBoolPtr(got, tc.want) {
				t.Fatalf("IsOpenablePath(%v, %q) = %s want %s", tc.roots, tc.pathQuery, boolPtrStr(got), boolPtrStr(tc.want))
			}
		})
	}
}

func TestFolderOfKeyAndKeyInFolder(t *testing.T) {
	folderCases := []struct {
		key, want string
	}{
		{"C:/temp/a.txt", "C:/temp"},
		{"C:/temp", "C:"},
		{"C:", ""},
		{"C:/", ""},
		{"/tmp/a.txt", "/tmp"},
		{"/tmp", "/"},
		{"/", ""},
		{"sub/a.txt", "sub"},
		{"a.txt", "."},
		{".", ""},
		{"@scratch/a.txt", "@scratch"},
		{"@scratch", ""},
		{"", ""},
	}
	for _, tc := range folderCases {
		if got := evidence.FolderOfKey(tc.key); got != tc.want {
			t.Errorf("FolderOfKey(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}

	inFolderCases := []struct {
		folder, key string
		wantRel     string
		wantOK      bool
	}{
		{".", "a.txt", "a.txt", true},
		{".", "sub/a.txt", "sub/a.txt", true},
		{".", "", "", false},
		{".", ".", "", false},
		{".", "@scratch/a.txt", "", false},
		{".", "/tmp/a.txt", "", false},
		{".", "C:/temp/a.txt", "", false},
		{"/", "/tmp/a.txt", "tmp/a.txt", true},
		{"/", "/", "", false},
		{"C:/", "C:/temp/a.txt", "temp/a.txt", true},
		{"C:", "C:/temp/a.txt", "temp/a.txt", true},
		{"C:/", "C:/", "", false},
		{"repo", "repo/a.txt", "a.txt", true},
		{"repo", "repository/a.txt", "", false},
		{"", "a.txt", "", false},
	}
	for _, tc := range inFolderCases {
		rel, ok := evidence.KeyInFolder(tc.folder, tc.key)
		if rel != tc.wantRel || ok != tc.wantOK {
			t.Errorf("KeyInFolder(%q, %q) = (%q, %v), want (%q, %v)", tc.folder, tc.key, rel, ok, tc.wantRel, tc.wantOK)
		}
	}
}

func boolPtr(b bool) *bool { return &b }

func sameBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func boolPtrStr(p *bool) string {
	if p == nil {
		return "nil"
	}
	if *p {
		return "true"
	}
	return "false"
}

func TestRecordedAndCitedNamesShareTheProjectBoundary(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{" z", "z"} {
		testutil.FailErr(t, "write neighbour", os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}
	_, recorded, ok := evidence.ResolveRecordedAbs(dir, " z")
	_, cited, citationOK := evidence.ResolveCitationAbs(dir, " z")
	if !ok || !citationOK || recorded != " z" || cited != "z" {
		t.Fatalf("recorded name %q (%t), citation %q (%t)", recorded, ok, cited, citationOK)
	}
	outside := t.TempDir()
	testutil.FailErr(t, "link outside", os.Symlink(outside, filepath.Join(dir, "out")))
	for _, name := range []string{"out/file", "../file", "z\x00"} {
		if _, _, ok := evidence.ResolveRecordedAbs(dir, name); ok {
			t.Errorf("accepted unsafe recorded address %q", name)
		}
	}
}
