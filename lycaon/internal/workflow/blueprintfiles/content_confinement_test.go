package blueprintfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadBlueprintFileEnforcesConfinementAndSizeCap(t *testing.T) {
	prevMax := maxBlueprintFileBytes
	t.Cleanup(func() { maxBlueprintFileBytes = prevMax })
	maxBlueprintFileBytes = 64

	projectDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	testutil.FailErr(t, "write outside secret", os.WriteFile(outside, []byte("secret"), 0o600))

	bpDir := filepath.Join(projectDir, ".paintedwolf", "blueprints")
	testutil.FailErr(t, "mkdir blueprints", os.MkdirAll(bpDir, 0o755))
	testutil.FailErr(t, "write valid blueprint", os.WriteFile(filepath.Join(bpDir, "plan.md"), []byte("# Plan\n"), 0o644))
	testutil.FailErr(t, "write oversized blueprint", os.WriteFile(filepath.Join(bpDir, "big.md"), []byte(strings.Repeat("a", 128)), 0o644))
	testutil.FailErr(t, "symlink outside blueprint", os.Symlink(outside, filepath.Join(bpDir, "escape.md")))

	got, err := ReadBlueprintFile(t.Context(), settled{}, "project", projectDir, ".paintedwolf/blueprints/plan.md")
	testutil.FailErr(t, "read valid blueprint", err)
	if got != "# Plan\n" {
		t.Fatalf("got %q, want %q", got, "# Plan\n")
	}

	for _, bad := range []string{"../secret.md", "/etc/passwd", ".paintedwolf/blueprints/escape.md", ".paintedwolf/blueprints/big.md"} {
		if _, err := ReadBlueprintFile(t.Context(), settled{}, "project", projectDir, bad); err == nil {
			t.Fatalf("ReadBlueprintFile(%q) succeeded, want error", bad)
		}
	}
}
