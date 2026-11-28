package wiring

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTE02SampleCrashChildBuildPhases(t *testing.T) {
	referenceDir := t.TempDir()
	clean := sampleCrashChildBuilds(t, referenceDir, "turn", "", finishedExit)
	points := readCommitPoints(t, referenceDir)
	requirePinnedCommitPoints(t, points)
	boot := sampleCrashChildBuilds(t, referenceDir, "boot", "", 0)
	reference := readCrashRun(t, referenceDir, boot)
	checkCrashRun(t, reference, reference)
	logCrashCell(t, clean, boot)

	middle := points[len(points)/2]
	t.Run(middle, func(t *testing.T) {
		dir := t.TempDir()
		killed := sampleCrashChildBuilds(t, dir, "turn", middle, crashExit)
		boot := sampleCrashChildBuilds(t, dir, "boot", "", 0)
		checkCrashRun(t, readCrashRun(t, dir, boot), reference)
		logCrashCell(t, killed, boot)
	})
}

func sampleCrashChildBuilds(t *testing.T, dir, mode, killAt string, wantExit int) crashChild {
	t.Helper()
	path := filepath.Join(dir, mode+"-performance.jsonl")
	t.Setenv("LYCAON_PERF_DEBUG", "1")
	t.Setenv("LYCAON_PERF_DEBUG_FILE", path)
	child, err := runCrashChild(mode, dir, killAt)
	testutil.FailErr(t, "run crash child build sample", err)
	if child.code != wantExit {
		t.Fatalf("%s child exited %d, want %d\n%s", mode, child.code, wantExit, child.output)
	}

	file, err := os.Open(path)
	testutil.FailErr(t, "open child performance log", err)
	defer file.Close()
	builds := 0
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var record observability.PerformanceRecord
		testutil.FailErr(t, "decode child performance record", json.Unmarshal(scanner.Bytes(), &record))
		if record.Operation == "app.build" {
			builds++
			t.Logf("TE02 app.build child=%s sequence=%d %s", mode, builds, scanner.Text())
		}
	}
	testutil.FailErr(t, "read child performance log", scanner.Err())
	wantBuilds := 1
	if mode == "boot" {
		wantBuilds = 2
	}
	if builds != wantBuilds {
		t.Fatalf("%s child recorded %d app builds, want %d\n%s", mode, builds, wantBuilds, child.output)
	}
	return child
}
