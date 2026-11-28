package wiring

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hostexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
)

const sampleCrashCommandPath = "resolved-command-path"

func TestTE02SampleCrashChildBuildPhases(t *testing.T) {
	referenceDir := t.TempDir()
	clean := sampleCrashChildBuilds(t, referenceDir, "turn", "", finishedExit)
	commandPath, err := os.ReadFile(filepath.Join(referenceDir, sampleCrashCommandPath))
	testutil.FailErr(t, "read reference command PATH", err)
	if len(commandPath) == 0 {
		t.Fatal("reference command PATH is empty")
	}
	want := fmt.Sprintf("%x", sha256.Sum256(commandPath))
	requireCrashPath(t, clean, want, "turn")

	points := readCommitPoints(t, referenceDir)
	requirePinnedCommitPoints(t, points)
	boot := sampleCrashChildBuilds(t, referenceDir, "boot", "", 0)
	requireCrashPath(t, boot, want, "first", "second")
	reference := readCrashRun(t, referenceDir, boot)
	checkCrashRun(t, reference, reference)
	logCrashCell(t, clean, boot)

	middle := points[len(points)/2]
	for _, configured := range []bool{false, true} {
		name := "probed"
		if configured {
			name = "configured"
		}
		t.Run(name, func(t *testing.T) {
			if configured {
				t.Setenv("LYCAON_COMMAND_PATH", string(commandPath))
			}
			dir := t.TempDir()
			killed := sampleCrashChildBuilds(t, dir, "turn", middle, crashExit)
			boot := sampleCrashChildBuilds(t, dir, "boot", "", 0)
			requireCrashPath(t, killed, want, "turn")
			requireCrashPath(t, boot, want, "first", "second")
			checkCrashRun(t, readCrashRun(t, dir, boot), reference)
			logCrashCell(t, killed, boot)
		})
	}
}

func logCrashPath(t *testing.T, dir, phase string) {
	t.Helper()
	if os.Getenv("LYCAON_PERF_DEBUG") != "1" {
		return
	}
	value := []byte(hostexec.ResolvedPathValue())
	fmt.Fprintf(os.Stderr, "TE02_PATH %s %x\n", phase, sha256.Sum256(value))
	if phase == "turn" {
		testutil.FailErr(t, "record effective command PATH", os.WriteFile(filepath.Join(dir, sampleCrashCommandPath), value, 0o600))
	}
}

func requireCrashPath(t *testing.T, child crashChild, want string, phases ...string) {
	t.Helper()
	var got []string
	for line := range strings.SplitSeq(child.output, "\n") {
		if path, ok := strings.CutPrefix(line, "TE02_PATH "); ok {
			got = append(got, path)
		}
	}
	if len(got) != len(phases) {
		t.Fatalf("recorded command PATH for %d builds, want %d", len(got), len(phases))
	}
	for i, phase := range phases {
		if expected := phase + " " + want; got[i] != expected {
			t.Fatalf("effective command PATH changed: got %q, want %q", got[i], expected)
		}
		t.Logf("TE02 ordered command PATH digest %s", got[i])
	}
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
