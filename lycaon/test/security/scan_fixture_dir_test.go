package security

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestScanFixtureDirIsIsolatedGitRepo(t *testing.T) {
	dir := ScanFixtureDir(t)
	sourceDir := filepath.Join(TestdataDir(t), "scan")
	if dir == sourceDir || strings.HasPrefix(dir, sourceDir+string(filepath.Separator)) {
		t.Fatalf("ScanFixtureDir(%q) must not return the live checkout fixture %q", dir, sourceDir)
	}
	if info, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !info.IsDir() {
		t.Fatalf("expected isolated .git directory in %s: err=%v", dir, err)
	}
	topLevel := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "--show-toplevel"))
	wantTop, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", dir, err)
	}
	gotTop, err := filepath.EvalSymlinks(topLevel)
	if err != nil {
		t.Fatalf("eval symlinks %s: %v", topLevel, err)
	}
	if gotTop != wantTop {
		t.Fatalf("git toplevel = %q, want isolated dir %q", gotTop, wantTop)
	}
	for _, name := range []string{"vuln.go", "secrets.env", "package-lock.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected copied fixture file %s in %s: %v", name, dir, err)
		}
	}
}
