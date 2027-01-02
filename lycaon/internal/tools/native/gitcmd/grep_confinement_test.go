package gitcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitGrepValidatesConfinementBeforeProbingOperand(t *testing.T) {
	h := newHarness(t)

	// Positive: in-repo file operand before -- works.
	ok := h.exec("git", "grep", "one", "a.txt")
	if ok.err != nil || ok.result.Status != 0 || !strings.Contains(ok.stdout, "a.txt:one") {
		t.Fatalf("in-repo git grep = (status=%d, err=%v, stdout=%q, stderr=%q)", ok.result.Status, ok.err, ok.stdout, ok.stderr)
	}

	// Negative: out-of-repo operands (existing vs missing) must both fail confinement
	// identically before any filesystem Lstat probe.
	outsideDir := t.TempDir()
	outsideExists := filepath.Join(outsideDir, "exists.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideExists, []byte("one\n"), 0o600))
	outsideMissing := filepath.Join(outsideDir, "missing.txt")

	rExists := h.exec("git", "grep", "one", outsideExists)
	rMissing := h.exec("git", "grep", "one", outsideMissing)
	if rExists.err == nil {
		t.Fatalf("out-of-repo existing path was not rejected: status=%d stderr=%q", rExists.result.Status, rExists.stderr)
	}
	if rMissing.err == nil {
		t.Fatalf("out-of-repo missing path was not rejected before Lstat: status=%d stderr=%q", rMissing.result.Status, rMissing.stderr)
	}
	if strings.Contains(rExists.stderr, "ambiguous argument") || strings.Contains(rMissing.stderr, "ambiguous argument") {
		t.Fatalf("out-of-repo operand reached Lstat oracle: exists=%q missing=%q", rExists.stderr, rMissing.stderr)
	}
}

// A path can begin with the name of a branch. Git keeps a branch as a file, so
// that nothing can be below it.
func TestGitGrepSearchesBelowAFolderNamedLikeABranch(t *testing.T) {
	h := newHarness(t)
	h.git("branch", "sub")
	for _, operand := range []string{"sub/b.txt", "sub/"} {
		if r := h.exec("git", "grep", "bee", operand); r.err != nil || r.result.Status != 0 || r.stdout != "sub/b.txt:bee\n" {
			t.Errorf("git grep in %s = (status=%d, err=%v, stdout=%q, stderr=%q)", operand, r.result.Status, r.err, r.stdout, r.stderr)
		}
	}
}
