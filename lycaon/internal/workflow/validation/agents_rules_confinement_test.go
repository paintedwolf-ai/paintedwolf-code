package validation

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRulePathExistsRejectsTraversalAndSymlinks(t *testing.T) {
	moduleRoot := t.TempDir()
	projectDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.yaml")
	testutil.FailErr(t, "write outside rule", os.WriteFile(outside, []byte("rule: 1\n"), 0o600))

	localRule := filepath.Join(projectDir, "rules", "ok.yaml")
	testutil.FailErr(t, "mkdir project rules", os.MkdirAll(filepath.Dir(localRule), 0o755))
	testutil.FailErr(t, "write local rule", os.WriteFile(localRule, []byte("rule: 1\n"), 0o644))
	testutil.FailErr(t, "symlink outside rule", os.Symlink(outside, filepath.Join(projectDir, "rules", "escape.yaml")))

	if !rulePathExists(moduleRoot, projectDir, "rules/ok.yaml") {
		t.Fatal("rulePathExists rejected valid in-project rule")
	}
	for _, bad := range []string{
		outside,
		"../" + filepath.Base(filepath.Dir(outside)) + "/outside.yaml",
		"rules/escape.yaml",
		"..",
		"/etc/passwd",
	} {
		if rulePathExists(moduleRoot, projectDir, bad) {
			t.Fatalf("rulePathExists(%q) = true, want false", bad)
		}
	}
}
