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
