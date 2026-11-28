package wiring

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	crashPhasePrefix         = "TE02_PHASE"
	crashPhaseParentStartEnv = "PW_TEST_CRASH_PARENT_START_NS"
)

var crashPhaseTestMainAt time.Time

func enterCrashPhaseTestMain() {
	entered := time.Now()
	started, err := strconv.ParseInt(os.Getenv(crashPhaseParentStartEnv), 10, 64)
	if err != nil {
		return
	}
	_ = os.Unsetenv(crashPhaseParentStartEnv)
	crashPhaseTestMainAt = entered
	crashPhaseActive = true
	fmt.Fprintf(os.Stderr, "%s spawn-to-test-main=%s\n", crashPhasePrefix, entered.Sub(time.Unix(0, started)))
}

func logCrashCell(t *testing.T, turn, boot crashChild) {
	t.Helper()
	t.Logf("TE02 phases turn [%s] boot [%s]", crashPhaseSummary(turn.output), crashPhaseSummary(boot.output))
}

func crashPhaseSummary(output string) string {
	var phases []string
	for line := range strings.SplitSeq(output, "\n") {
		if phase, ok := strings.CutPrefix(line, crashPhasePrefix+" "); ok {
			phases = append(phases, phase)
		}
	}
	return strings.Join(phases, " ")
}

func traceCrashDump(t *testing.T, dir, file string) {
	t.Helper()
	started := time.Now()
	store := dumpStore(t, filepath.Join(dir, crashStore))
	logCrashPhase(file+"-read", started)
	started = time.Now()
	writeCrashJSON(t, filepath.Join(dir, file), store)
	logCrashPhase(file+"-write", started)
}
