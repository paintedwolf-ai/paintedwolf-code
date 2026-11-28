package wiring

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	hostexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
)

const sampleCrashCommandPath = "resolved-command-path"

func TestTE02SampleCrashChildBuildPhases(t *testing.T) {
	referenceDir := t.TempDir()
	clean := sampleCrashChildBuilds(t, referenceDir, "turn", "", finishedExit)
	commandPath, err := os.ReadFile(filepath.Join(referenceDir, sampleCrashCommandPath+"-turn"))
	testutil.FailErr(t, "read reference command PATH", err)
	if len(commandPath) == 0 {
		t.Fatal("reference command PATH is empty")
	}

	points := readCommitPoints(t, referenceDir)
	requirePinnedCommitPoints(t, points)
	boot := sampleCrashChildBuilds(t, referenceDir, "boot", "", 0)
	requireCrashPath(t, referenceDir, commandPath, "turn", "first", "second")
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
			requireCrashPath(t, dir, commandPath, "turn", "first", "second")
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
	testutil.FailErr(t, "record effective command PATH", os.WriteFile(filepath.Join(dir, sampleCrashCommandPath+"-"+phase), value, 0o600))
}

func requireCrashPath(t *testing.T, dir string, want []byte, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		got, err := os.ReadFile(filepath.Join(dir, sampleCrashCommandPath+"-"+phase))
		testutil.FailErr(t, "read effective command PATH for "+phase, err)
		digest := sha256.Sum256(got)
		if !bytes.Equal(got, want) {
			t.Fatalf("effective command PATH changed in %s: got digest %x, want %x", phase, digest, sha256.Sum256(want))
		}
		t.Logf("TE02 ordered command PATH digest %s %x", phase, digest)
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
