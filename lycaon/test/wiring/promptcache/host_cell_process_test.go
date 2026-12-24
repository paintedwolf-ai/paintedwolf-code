package promptcache

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// hostCellReportEnv names the file a cell's own process writes its inventory to.
const hostCellReportEnv = "PW_HOST_CELL_REPORT"

// runHostCellProcess runs the calling cell in a process of its own. A host sets
// its process's configuration directory and clears process-wide source stores,
// so cells cannot share a process while they run beside each other.
func runHostCellProcess(t *testing.T) HostWorkloadCellInventory {
	t.Helper()
	report := filepath.Join(t.TempDir(), "cell.json")
	path := strings.Split(t.Name(), "/")
	for i, name := range path {
		path[i] = "^" + regexp.QuoteMeta(name) + "$"
	}
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	cmd := exec.CommandContext(t.Context(), self, "-test.run="+strings.Join(path, "/"), "-test.count=1", "-test.v")
	if testing.Short() {
		cmd.Args = append(cmd.Args, "-test.short")
	}
	if dir := os.Getenv("PW_GO_CHILD_COVERDIR"); dir != "" && testing.CoverMode() != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
	}
	// As many cells run at once as the package was granted processors.
	cmd.Env = append(os.Environ(), hostCellReportEnv+"="+report, "GOMAXPROCS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cell process: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("cell process wrote no inventory: %v\n%s", err, out)
	}
	var inv HostWorkloadCellInventory
	testutil.FailErr(t, "decode cell inventory", json.Unmarshal(raw, &inv))
	return inv
}

func writeHostCellReport(t *testing.T, path string, inv HostWorkloadCellInventory) {
	t.Helper()
	raw, err := json.Marshal(inv)
	testutil.FailErr(t, "encode cell inventory", err)
	testutil.FailErr(t, "write cell inventory", os.WriteFile(path, raw, 0o600))
}
