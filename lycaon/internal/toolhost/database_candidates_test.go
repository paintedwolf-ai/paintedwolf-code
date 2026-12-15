package toolhost

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testsetup/relationships"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Stage the installed sidecar's complete config tree once per candidate.
// Projection sweeps use only the in-memory fixture and start no processes.
func installDatabaseCandidate(t *testing.T, owner, recovery string) *extpacks.EffectiveCatalog {
	t.Helper()
	root := filepath.Join(t.TempDir(), "candidate")
	script := filepath.Join(testutil.CheckoutRoot(t), "scripts", "coordinator-benchmark", "workspace_candidates.py")
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", script, "--root", root, "--skill", owner, "--recovery", recovery)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stage installed trial config: %v (%s)", err, raw)
	}
	var receipt struct {
		Config  string                            `json:"config_sha256"`
		Changes map[string]struct{ After string } `json:"changes"`
	}
	testutil.FailErr(t, "decode candidate inventory", json.Unmarshal(raw, &receipt))
	t.Logf("skill=%s recovery=%s config_sha256=%s changes=%v", owner, recovery, receipt.Config, receipt.Changes)
	if owner == "stock" {
		owner = ""
	}
	expected := relationships.Resources(t, owner, recovery == "tables")
	if len(receipt.Config) != 64 || len(receipt.Changes) != len(expected) {
		t.Fatal("missing identity or unexpected config changes")
	}
	// Check actual resource restoration, including absence of a file that
	// exists solely in a candidate. Generation arithmetic alone cannot prove it.
	snapshot := func() map[config.Rel]string {
		out := map[config.Rel]string{}
		for path := range expected {
			body, readErr := config.Read(path)
			if errors.Is(readErr, fs.ErrNotExist) {
				continue
			}
			testutil.FailErr(t, "inspect resource state", readErr)
			out[path] = string(body)
		}
		return out
	}
	before := snapshot()
	t.Cleanup(func() {
		if !maps.Equal(before, snapshot()) {
			t.Error("candidate resources escaped trial")
		}
	})
	configtest.Use(t, os.DirFS(filepath.Join(root, config.ConfigDirName)))
	for name, body := range expected {
		data, err := config.Read(name)
		testutil.FailErr(t, "read installed candidate", err)
		if string(data) != body || receipt.Changes[name.String()].After != fmt.Sprintf("%x", sha256.Sum256(data)) {
			t.Fatalf("unexpected payload for %s", name)
		}
	}
	catalog, err := extpacks.ResolveStockCatalog(t.Context(), nil)
	testutil.FailErr(t, "resolve installed catalog", err)
	return catalog
}
