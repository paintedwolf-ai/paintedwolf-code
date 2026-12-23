package packageexec

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A protected prefix describes policy even if a regular file currently
// occupies one of its parent paths.
func TestSensitiveProjectReadsIncludesConfiguredDescendant(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	parent := filepath.Join(root, "archive")
	ordinary := filepath.Join(root, "ordinary")
	for _, name := range []string{parent, ordinary} {
		testutil.FailErr(t, "write project file", os.WriteFile(name, []byte("data"), 0o600))
	}

	dir := t.TempDir()
	body := fmt.Sprintf(`version: 1
locations:
  - id: project-secret
    title: Project secret
    mode: read
    protected: true
    paths: [%q]
`, filepath.Join(parent, "secret"))
	testutil.FailErr(t, "write catalog", os.WriteFile(filepath.Join(dir, "paths.yaml"), []byte(body), 0o600))
	catalog, err := sensitivepath.Load(sensitivepath.Dir(dir))
	testutil.FailErr(t, "load catalog", err)

	service := Service{sensitive: catalog}
	if got := service.sensitiveProjectReads(root); !slices.Equal(got, []string{parent}) {
		t.Fatalf("sensitive project reads = %q, want only %q", got, parent)
	}
}
