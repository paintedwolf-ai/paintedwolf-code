package sourcecatalog

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func cf03AllIndexedPaths(t *testing.T, r *IndexReader, scope FileScope) []string {
	t.Helper()
	var out []string
	cursor := ""
	for {
		page, err := r.FilePathsPage(t.Context(), scope, cursor, TreeFilePageLimit)
		testutil.FailErr(t, "page indexed files", err)
		out = append(out, page...)
		if len(page) < TreeFilePageLimit {
			break
		}
		cursor = page[len(page)-1]
	}
	return out
}

// TestCF03_K02_INC03_ColdWalkCoverage replays incident slot K02-INC-03:
// 2,000+ entry synthetic tree queried while initial walk has no completed generation.
func TestCF03_K02_INC03_ColdWalkCoverage(t *testing.T) {
	c, root := indexFixture(t)
	for i := range 2050 {
		writeIndexFile(t, root.Path, fmt.Sprintf("pkg_%02d/file_%04d.go", i%20, i), "package p\n")
	}
	s, w := indexWalkFixture(t, c, root)
	defer closeIndexWalkFixture(t, w)

	// Before any directory is published (completed_generation=0), no complete-looking empty answer.
	if _, err := openIndexReader(t, s); err == nil {
		t.Fatal("K02-INC-03: cold walk with completed_generation=0 published an empty generation")
	}
	// Step only the root directory "." so walk is actively scanning (partial).
	if dir := stepIndexDir(t, w); dir != "." {
		t.Fatalf("K02-INC-03: expected first frontier dir '.', got %q", dir)
	}
	_ = stepIndexDir(t, w) // step one child dir
	r, err := openIndexReader(t, s)
	testutil.FailErr(t, "K02-INC-03 open active walk", err)
	cov, err := r.Coverage(t.Context())
	testutil.FailErr(t, "K02-INC-03 coverage", err)
	if cov.DiscoveryComplete || cov.Exhaustive() || !cov.Pending() {
		t.Fatalf("K02-INC-03: active first walk must report !DiscoveryComplete & Pending, got %+v", cov)
	}
	cnt, err := r.FileCount(t.Context(), FileScope{Audience: HumanAudience, IncludeHidden: true})
	testutil.FailErr(t, "K02-INC-03 partial count", err)
	if cnt == 0 || cnt >= 2050 {
		t.Fatalf("K02-INC-03: expected partial count in (0,2050), got %d", cnt)
	}
}

// TestCF03_K02_INC04_UnreadableAndUnconfinedCoexistence replays incident slot K02-INC-04:
// chmod 000 unreadable subtree + symlink pointing outside root coexisting with healthy files.
func TestCF03_K02_INC04_UnreadableAndUnconfinedCoexistence(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 is bypassed as root")
	}
	c, root := indexFixture(t)
	outside := t.TempDir()
	writeIndexFile(t, outside, "secret_outside.txt", "must-not-be-read")
	writeIndexFile(t, root.Path, "healthy/ok.txt", "healthy")
	unreadableDir := filepath.Join(root.Path, "locked")
	writeIndexFile(t, root.Path, "locked/hidden.txt", "locked")
	testutil.FailErr(t, "symlink outside", os.Symlink(outside, filepath.Join(root.Path, "escape_link")))
	testutil.FailErr(t, "chmod 000", os.Chmod(unreadableDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o755) })

	r := waitIndex(t, c, root)
	cov, err := r.Coverage(t.Context())
	testutil.FailErr(t, "K02-INC-04 coverage", err)
	if cov.FailedDirectories < 1 || cov.Exhaustive() {
		t.Fatalf("K02-INC-04: expected FailedDirectories>=1 & !Exhaustive, got %+v", cov)
	}
	paths := cf03AllIndexedPaths(t, r, FileScope{Audience: HumanAudience, IncludeHidden: true})
	if !slices.Contains(paths, "healthy/ok.txt") {
		t.Fatalf("K02-INC-04: healthy file missing alongside unreadable dir: %v", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "secret_outside") || strings.Contains(p, "escape_link/") {
			t.Fatalf("K02-INC-04: unconfined outside path leaked into catalog: %s", p)
		}
	}
}
