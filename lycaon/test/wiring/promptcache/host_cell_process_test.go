package promptcache

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// hostCellReportEnv makes a process run one cell and names the file for its inventory.
const hostCellReportEnv = "PW_HOST_CELL_REPORT"

// runHostCellProcess runs the calling cell in a process of its own. A host sets
// its process's configuration directory and clears process-wide source stores,
// so two hosts cannot share a process.
func runHostCellProcess(t *testing.T) HostWorkloadCellInventory {
	t.Helper()
	report := filepath.Join(t.TempDir(), "cell.json")
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	only := "^" + strings.ReplaceAll(regexp.QuoteMeta(t.Name()), "/", "$/^") + "$"
	// The cell gives up before this test does, so its report of what it waited for arrives here.
	cmd := exec.CommandContext(t.Context(), self, "-test.run="+only, "-test.count=1", "-test.v",
		"-test.timeout="+testutil.WaitTimeout(t).String())
	if testing.Short() {
		cmd.Args = append(cmd.Args, "-test.short")
	}
	if dir := os.Getenv("PW_GO_CHILD_COVERDIR"); dir != "" && testing.CoverMode() != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir)
	}
	cmd.Env = append(os.Environ(), hostCellReportEnv+"="+report)
	if !testutil.RaceEnabled {
		// Each cell takes one of the processors the package was granted.
		cmd.Env = append(cmd.Env, "GOMAXPROCS=1")
	}
	// A process the cell left behind must not hold back its report.
	cmd.WaitDelay = time.Second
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

// writeHostCell is the child side of runHostCellProcess.
func writeHostCell(t *testing.T, cfg ConfigBudgetSnapshot, cell hostCell, report string) {
	t.Helper()
	raw, err := json.Marshal(runHost48Cell(t, cfg, cell))
	testutil.FailErr(t, "encode cell inventory", err)
	testutil.FailErr(t, "write cell inventory", os.WriteFile(report, raw, 0o600))
}
