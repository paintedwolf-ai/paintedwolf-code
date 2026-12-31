//go:build linux

package launchguard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// nativeCoverageMode is the managed test binary's counter mode; covdata refuses
// to combine profiles written in different modes.
func nativeCoverageMode() string {
	if mode := testing.CoverMode(); mode != "" {
		return mode
	}
	return "atomic"
}

// Native counters must be convertible together with the managed parent's mode.
func requireManagedNativeCoverageMerge(t *testing.T, build, directory, overlay, linked string) {
	t.Helper()
	mode := nativeCoverageMode()
	parent := filepath.Join(build, "pw-launch-parent-mode")
	goBuild(t, parent, "github.com/lycaon/lycaon/cmd/pw-launch", linked,
		"-cover", "-covermode="+mode,
		"-coverpkg=github.com/lycaon/lycaon/internal/launchguard,github.com/lycaon/lycaon/cmd/pw-launch",
		"-overlay="+overlay, launchCoverageTool(t, overlay))
	cmd := exec.Command(parent)
	output, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 23 || len(output) != 0 {
		t.Fatalf("managed parent-mode executable did not retain the actual overlay: error=%v output=%q", err, output)
	}
	parentCounters, err := filepath.Glob(filepath.Join(directory, "coverage", fmt.Sprintf("covcounters.*.%d.*", cmd.Process.Pid)))
	testutil.FailErr(t, "locate managed parent-mode counters", err)
	if len(parentCounters) == 0 {
		t.Fatalf("managed parent-mode executable PID %d emitted no coverage counters", cmd.Process.Pid)
	}
	allCounters, err := filepath.Glob(filepath.Join(directory, "coverage", "covcounters.*"))
	testutil.FailErr(t, "locate combined native counters", err)
	if len(allCounters) < 2 {
		t.Fatalf("combined coverage directory has %d counter files, want at least 2 (one per program)", len(allCounters))
	}
	profile := filepath.Join(build, "managed-native.out")
	output, err = exec.Command("go", "tool", "covdata", "textfmt", "-i="+filepath.Join(directory, "coverage"), "-o="+profile).CombinedOutput()
	if err != nil {
		t.Fatalf("native profiles cannot join managed %s coverage: %v: %s", mode, err, output)
	}
	raw, err := os.ReadFile(profile)
	testutil.FailErr(t, "read converted native and managed counters", err)
	if !strings.Contains(string(raw), "github.com/lycaon/lycaon/internal/launchguard/") {
		t.Fatal("converted profiles lost actual launchguard source attribution")
	}
}
