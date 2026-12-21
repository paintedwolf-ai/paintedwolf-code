//go:build unix

package sourcecatalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPathCandidatesSelectiveRevokeNestedParentBeforePage2(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "sel-revoke-p2")
	writeFixture(t, startWatch(), "package p\n", "p1/sub/target.go", "p2/sub/target.go")
	waitIndex(t, c, root)
	waitCtx, waitDur := openCandidatesBudget(t)
	it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
		Scope:                 FileScope{Audience: HumanAudience, IncludeHidden: true},
		RequiredLiterals:      []string{"target.go"},
		LiteralsCaseSensitive: true,
		PageSize:              1,
	})
	testutil.FailErr(t, "open selective nested", err)
	t.Cleanup(func() { _ = it.Close() })
	requireCompleteCandidates(t, it)
	page1, err := it.NextPage(t.Context())
	testutil.FailErr(t, "selective page 1", err)
	if len(page1) != 1 || page1[0].Path != "p1/sub/target.go" {
		t.Fatalf("page 1=%+v want p1/sub/target.go", page1)
	}

	// validateOneDirectory checks directory stamp/mode in addition to open, so
	// chmod 000 invalidates coverage on both non-root and privileged Unix hosts.
	p2Dir := filepath.Join(root.Path, "p2")
	testutil.FailErr(t, "chmod 000 p2", os.Chmod(p2Dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(p2Dir, 0o755) })
	if page2, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) || len(page2) != 0 {
		t.Fatalf("expected ErrCoverageInvalidated and 0 stale rows, got page=%+v err=%v", page2, err)
	}
	if it.LastEmittedPath() != page1[0].Path {
		t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), page1[0].Path)
	}
	testutil.FailErr(t, "restore p2", os.Chmod(p2Dir, 0o755))
}

func TestPathCandidatesBarrierPermissionRevocationAfterPage1(t *testing.T) {
	c, root, startWatch := newTestCatalogWithWatch(t, "barrier-chmod")
	writeFixture(t, startWatch(), "package a\n", "a/01.go", "a/02.go", "b/01.go", "b/02.go")
	waitIndex(t, c, root)
	waitCtx, waitDur := openCandidatesBudget(t)
	it, _, err := c.Trees.OpenPathCandidates(waitCtx, "p", root, waitDur, PathCandidateQuery{
		Scope:    FileScope{Audience: HumanAudience, IncludeHidden: true},
		PageSize: 2,
	})
	testutil.FailErr(t, "open barrier-chmod", err)
	t.Cleanup(func() { _ = it.Close() })
	requireCompleteCandidates(t, it)
	page1, err := it.NextPage(t.Context())
	testutil.FailErr(t, "page 1", err)
	if len(page1) != 2 {
		t.Fatalf("page 1 len=%d want 2", len(page1))
	}

	// Page 1 emitted "." and "a", so DFS stack top is "a". Revoke "a" permissions
	// directly without calling InvalidateRoot to prove delivery-time access check
	// (stamp/mode validation triggers on both non-root and privileged Unix hosts).
	aDir := filepath.Join(root.Path, "a")
	testutil.FailErr(t, "chmod 000 a", os.Chmod(aDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(aDir, 0o755) })
	if _, err := it.NextPage(t.Context()); !errors.Is(err, ErrCoverageInvalidated) {
		t.Fatalf("expected ErrCoverageInvalidated on chmod 000, got %v", err)
	}
	if it.LastEmittedPath() != page1[len(page1)-1].Path {
		t.Fatalf("LastEmittedPath=%q want %q", it.LastEmittedPath(), page1[len(page1)-1].Path)
	}
	testutil.FailErr(t, "restore a", os.Chmod(aDir, 0o755))
}
