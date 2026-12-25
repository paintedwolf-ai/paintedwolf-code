package guidance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostVerifyFindingAgainstTreeBoundsReadAcrossGrowthRace(t *testing.T) {
	prevMax := maxTreeVerifyBytes
	prevHook := beforeTreeVerifyRead
	t.Cleanup(func() {
		maxTreeVerifyBytes = prevMax
		beforeTreeVerifyRead = prevHook
	})
	maxTreeVerifyBytes = 64

	rootDir := t.TempDir()
	target := filepath.Join(rootDir, "main.go")
	body := "package main\nfunc verifyTarget() {}\n"
	testutil.FailErr(t, "write target", os.WriteFile(target, []byte(body), 0o644))
	roots := evidence.CitationRoots{ProjectDir: rootDir}

	beforeTreeVerifyRead = nil
	if !HostVerifyFindingAgainstTree(roots, "main.go", 2, "func verifyTarget() {}") {
		t.Fatal("HostVerifyFindingAgainstTree rejected valid in-bound excerpt")
	}

	// File grown past limit after stat but before read must fail closed.
	beforeTreeVerifyRead = func() {
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_APPEND, 0o644)
		if err == nil {
			_, _ = f.WriteString(strings.Repeat("z", 128))
			_ = f.Close()
		}
	}
	if HostVerifyFindingAgainstTree(roots, "main.go", 2, "func verifyTarget() {}") {
		t.Fatal("HostVerifyFindingAgainstTree succeeded after file grew past maxTreeVerifyBytes")
	}

	// Symlink escaping root must fail closed.
	outside := filepath.Join(t.TempDir(), "outside.go")
	testutil.FailErr(t, "write outside", os.WriteFile(outside, []byte(body), 0o600))
	testutil.FailErr(t, "symlink outside", os.Symlink(outside, filepath.Join(rootDir, "escape.go")))
	beforeTreeVerifyRead = nil
	if HostVerifyFindingAgainstTree(roots, "escape.go", 2, "func verifyTarget() {}") {
		t.Fatal("HostVerifyFindingAgainstTree followed outside symlink")
	}
}
