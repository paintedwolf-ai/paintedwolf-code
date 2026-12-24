package promptcache

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	// hostCellEnv names the cell a child process runs.
	hostCellEnv = "PW_HOST_CELL"
	// hostCellReportEnv names the file that process writes the cell's inventory to.
	hostCellReportEnv = "PW_HOST_CELL_REPORT"
)

// runHostCellProcess runs the cell in a process of its own. A host sets its
// process's configuration directory and clears process-wide source stores, so
// two hosts cannot share a process.
func runHostCellProcess(t *testing.T, cell hostCell) HostWorkloadCellInventory {
	t.Helper()
	report := filepath.Join(t.TempDir(), "cell.json")
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestHostCellProcess$", "-test.count=1", "-test.v")
	if testing.Short() {
		cmd.Args = append(cmd.Args, "-test.short")
	}
	if dir := os.Getenv("PW_GO_CHILD_COVERDIR"); dir != "" && testing.CoverMode() != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
	}
	// Each cell takes one of the processors the package was granted.
	cmd.Env = append(os.Environ(), hostCellEnv+"="+cell.id(), hostCellReportEnv+"="+report, "GOMAXPROCS=1")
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

// TestHostCellProcess is the child of runHostCellProcess.
func TestHostCellProcess(t *testing.T) {
	id := os.Getenv(hostCellEnv)
	if id == "" {
		return
	}
	cfg, err := LoadConfigBudgetSnapshot()
	testutil.FailErr(t, "LoadConfigBudgetSnapshot", err)
	cells := newHostMatrix(t, cfg).cells
	at := slices.IndexFunc(cells, func(c hostCell) bool { return c.id() == id })
	if at < 0 {
		t.Fatalf("no cell %q in this build's matrix", id)
	}
	raw, err := json.Marshal(runHost48Cell(t, cfg, cells[at]))
	testutil.FailErr(t, "encode cell inventory", err)
	testutil.FailErr(t, "write cell inventory", os.WriteFile(os.Getenv(hostCellReportEnv), raw, 0o600))
}
