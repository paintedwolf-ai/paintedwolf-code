// Package relationships stages skill comparison fixtures in a test's
// bundled source. It does not register a procedure in the installed pack.
package relationships

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	Trace     = "trace-a-system-invariant"
	Dedicated = "investigate-code-relationships"
	Reference = "references/callers.md"
)

func Fixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "lycaon", "internal", "testsetup", "relationships", "testdata", name))
	testutil.FailErr(t, "load skill fixture", err)
	return string(data)
}

// The same arm assembler prepares config roots for the installed harness
// and the compact deltas used by the high-frequency projection tests.
func assemble(t *testing.T, owner, feedback string, mode ...string) []byte {
	t.Helper()
	if owner == "" {
		owner = "stock"
	}
	script := filepath.Join(testutil.CheckoutRoot(t), "scripts", "coordinator-benchmark", "workspace_candidates.py")
	args := []string{"-I", "-B", script, "--skill", owner, "--recovery", feedback}
	cmd := exec.CommandContext(t.Context(), "python3", append(args, mode...)...)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("assemble candidate: %v (%s)", err, raw)
	}
	return raw
}

func Stage(t *testing.T, owner string) *extpacks.EffectiveCatalog {
	t.Helper()
	if owner != "" {
		var files map[config.Rel]string
		testutil.FailErr(t, "decode pack delta", json.Unmarshal(assemble(t, owner, "targeted", "--changes"), &files))
		configtest.Overlay(t, files)
	}
	return resolve(t)
}

// Install selects the complete on-disk config root, with the same authoritative
// directory listings as LYCAON_CONFIG_ROOT on the isolated sidecar.
func Install(t *testing.T, owner, feedback string) *extpacks.EffectiveCatalog {
	t.Helper()
	root := filepath.Join(t.TempDir(), "candidate")
	receipt := assemble(t, owner, feedback, "--root", root)
	t.Logf("candidate=%s", receipt)
	configtest.Use(t, os.DirFS(filepath.Join(root, config.ConfigDirName)))
	return resolve(t)
}

func resolve(t *testing.T) *extpacks.EffectiveCatalog {
	t.Helper()
	catalog, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "inventory study pack", err)
	return catalog
}
