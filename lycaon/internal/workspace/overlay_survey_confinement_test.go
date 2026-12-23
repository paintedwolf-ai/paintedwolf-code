package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestOverlaySurveyReadDirConfinesSymlinks(t *testing.T) {
	branchRoot := t.TempDir()
	outsideDir := t.TempDir()

	testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("outside"), 0o600))
	outsideSub := filepath.Join(outsideDir, "nested")
	testutil.FailErr(t, "mkdir outside nested", os.MkdirAll(outsideSub, 0o755))
	testutil.FailErr(t, "write outside nested file", os.WriteFile(filepath.Join(outsideSub, "inner.txt"), []byte("inner"), 0o600))

	inDir := filepath.Join(branchRoot, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(inDir, 0o755))
	testutil.FailErr(t, "write sub file", os.WriteFile(filepath.Join(inDir, "ok.txt"), []byte("ok"), 0o600))

	testutil.FailErr(t, "symlink outside dir", os.Symlink(outsideDir, filepath.Join(branchRoot, "escape")))
	testutil.FailErr(t, "symlink internal dir", os.Symlink(inDir, filepath.Join(branchRoot, "internal_link")))

	// Positive: normal subdirectory lists expected entry.
	entries, err := OverlaySurveyReadDir(branchRoot, "sub", sandbox.SurveyOptions{})
	testutil.FailErr(t, "read normal sub dir", err)
	if len(entries) != 1 || entries[0].Rel != "sub/ok.txt" {
		t.Fatalf("unexpected entries for sub: %+v", entries)
	}

	// Negative 1: symlinked subdirectory pointing outside branchRoot is refused.
	if _, err := OverlaySurveyReadDir(branchRoot, "escape", sandbox.SurveyOptions{}); err == nil {
		t.Fatal("OverlaySurveyReadDir followed symlinked directory outside branchRoot")
	}

	// Negative 2: nested path traversing a symlinked parent directory escaping branchRoot is refused.
	if _, err := OverlaySurveyReadDir(branchRoot, "escape/nested", sandbox.SurveyOptions{}); err == nil {
		t.Fatal("OverlaySurveyReadDir traversed symlinked parent directory outside branchRoot")
	}

	// Negative 3: symlinked directory leaf even inside branchRoot is refused.
	if _, err := OverlaySurveyReadDir(branchRoot, "internal_link", sandbox.SurveyOptions{}); err == nil {
		t.Fatal("OverlaySurveyReadDir followed symlinked directory leaf")
	}
}
