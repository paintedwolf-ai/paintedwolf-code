//go:build integration

package smoke_test

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// Use the same confined development server, document owner and scheduler
// as TestLycaonServeSmoke. This probe does not certify a release artifact.
func TestSessionDatabaseSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("serve fixture requires a full build")
	}
	probe := filepath.Join(smokeModuleRoot, "test", "smoke", "testdata", "database", "smoke_journey.py")
	cmd := exec.CommandContext(t.Context(), "python3", "-B", probe, sharedServeBin, t.TempDir())
	cmd.Dir = filepath.Dir(smokeModuleRoot)
	result, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("database smoke: %v\n%s", err, result)
	}
	t.Log(string(result))
}
