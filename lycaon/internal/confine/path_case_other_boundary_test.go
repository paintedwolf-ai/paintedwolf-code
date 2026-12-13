//go:build !darwin

package confine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProbeFoldBoundaries(t *testing.T) {
	// Negative: non-existent directory is undecided.
	if folds, decided := probeFold(filepath.Join(t.TempDir(), "absent")); folds || decided {
		t.Fatalf("probeFold(absent) = (%v, %v), want (false, false)", folds, decided)
	}

	// Negative: empty directory or digit-only entry cannot decide case-folding.
	empty := t.TempDir()
	testutil.FailErr(t, "write numeric entry", os.WriteFile(filepath.Join(empty, "12345"), []byte("x"), 0o644))
	if folds, decided := probeFold(empty); folds || decided {
		t.Fatalf("probeFold(digits only) = (%v, %v), want (false, false)", folds, decided)
	}

	// Positive: alphabetic entry decides case sensitivity without reading file contents.
	dir := t.TempDir()
	testutil.FailErr(t, "write alpha entry", os.WriteFile(filepath.Join(dir, "alpha"), []byte("x"), 0o644))
	if _, decided := probeFold(dir); !decided {
		t.Fatal("probeFold(alpha) did not decide case folding")
	}

	// Negative: dangling symlink is handled via os.Lstat without following target.
	symDir := t.TempDir()
	testutil.FailErr(t, "create dangling symlink", os.Symlink(filepath.Join(t.TempDir(), "missing"), filepath.Join(symDir, "betaLink")))
	if _, decided := probeFold(symDir); !decided {
		t.Fatal("probeFold(dangling symlink) failed to decide via Lstat")
	}
}
