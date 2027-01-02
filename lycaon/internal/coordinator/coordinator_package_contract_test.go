package coordinator_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

var deletedSessionCoordinatorFiles = []string{
	"prompt_loop.go",
	"tool_policy.go",
	"coordinator_context.go",
	"coordinator_playbook.go",
	"loop_wake.go",
	"loop_wake_policy.go",
}

func TestSessionPackageCoordinatorFilesRemoved(t *testing.T) {
	file := testpath.CallerFile()
	sessionDir := filepath.Join(filepath.Dir(file), "..", "session")
	for _, name := range deletedSessionCoordinatorFiles {
		path := filepath.Join(sessionDir, name)
		if _, err := os.Stat(path); err == nil {
			t.Errorf("session file %q should be removed (moved to coordinator)", name)
		}
	}
}

func TestAPICannotImportCoordinator(t *testing.T) {
	file := testpath.CallerFile()
	apiDir := filepath.Join(filepath.Dir(file), "..", "api")
	entries, err := os.ReadDir(apiDir)
	testutil.FailErr(t, "read directory entries", err)
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(apiDir, ent.Name()))
		testutil.FailErr(t, "read file", err)
		if strings.Contains(string(data), `"github.com/lycaon/lycaon/internal/coordinator"`) {
			t.Errorf("api package must not import coordinator: %s", ent.Name())
		}
	}
}
