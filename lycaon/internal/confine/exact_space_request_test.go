package confine

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPrepareRequestPreservesEdgeWhitespacePaths(t *testing.T) {
	base := fspath.CanonicalPath(t.TempDir())
	plainFile := filepath.Join(base, "a")
	spaceFile := filepath.Join(base, "a ")
	plainDir := filepath.Join(base, "d")
	spaceDir := filepath.Join(base, "d ")
	for _, f := range []string{plainFile, spaceFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("ok"), 0o600))
	}
	for _, d := range []string{plainDir, spaceDir} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o700))
	}

	// normalizePathList keeps trailing-space names distinct from plain names.
	gotList := normalizePathList([]string{plainFile, spaceFile})
	if !slices.Contains(gotList, spaceFile) || !slices.Contains(gotList, plainFile) || len(gotList) != 2 {
		t.Fatalf("normalizePathList = %#v, want both %q and %q", gotList, plainFile, spaceFile)
	}

	// normalizeProtectedPathGrants keeps both approved and resolved spellings exact.
	fileGrant := NewProtectedPathGrant(spaceFile)
	dirGrant := NewProtectedPathGrantWithTree(spaceDir, true)
	gotGrants := normalizeProtectedPathGrants([]ProtectedPathGrant{fileGrant, dirGrant})
	if len(gotGrants) != 2 {
		t.Fatalf("normalizeProtectedPathGrants len = %d, want 2: %+v", len(gotGrants), gotGrants)
	}
	if gotGrants[0].ApprovedPath != spaceFile || gotGrants[0].ResolvedPath != spaceFile {
		t.Fatalf("file grant = %+v, want exact %q", gotGrants[0], spaceFile)
	}
	if gotGrants[1].ApprovedPath != spaceDir || gotGrants[1].ResolvedPath != spaceDir || !gotGrants[1].Subtree {
		t.Fatalf("dir grant = %+v, want exact %q", gotGrants[1], spaceDir)
	}

	// Also verify Request scratch root preserves edge whitespace.
	req := Request{
		SessionScratchRoot: spaceDir,
	}
	if got := normalizePathList([]string{req.SessionScratchRoot}); len(got) != 1 || got[0] != spaceDir {
		t.Fatalf("SessionScratchRoot trimmed: %#v, want %q", got, spaceDir)
	}
}
