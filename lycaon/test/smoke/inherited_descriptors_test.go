//go:build darwin || linux

package smoke_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldScript reports, one line for each device and inode it is given, which of
// its descriptors are that file, whatever their numbers.
const heldScript = `import os, sys
held = {}
for fd in range(3, 1024):
    try:
        found = os.fstat(fd)
    except OSError:
        continue
    held.setdefault((str(found.st_dev), str(found.st_ino)), []).append(str(fd))
files = sys.argv[2:]
with open(sys.argv[1] + '.tmp', 'w') as report:
    for file in zip(files[::2], files[1::2]):
        report.write(' '.join(held.get(file, [])) + '\n')
os.rename(sys.argv[1] + '.tmp', sys.argv[1])
`

// The engine's parent leaves a file open at low and high numbers. The engine
// keeps it; the login shell it asks for PATH, the programs that run beside it
// and an agent's command never hold it, with the sandbox on and off. The marker
// of an outer engine reaches the programs without a lineage of their own: the
// login shell and an unsandboxed command. A sandboxed command carries the marker
// of its own launch instead.
func TestProgramsNeverHoldWhatTheEnginesParentLeftOpen(t *testing.T) {
	testutil.SkipIfShort(t, "starts the real engine")
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	outerMarker := strconv.Itoa(lineage.ChildFD)
	for _, mode := range []struct{ name, sandbox, commandMarker string }{
		{"sandboxed", "on", ""}, {"unsandboxed", "off", outerMarker},
	} {
		t.Run(mode.name, func(t *testing.T) {
			project, home := t.TempDir(), t.TempDir()
			stray, err := os.Create(filepath.Join(home, "stray"))
			testutil.FailErr(t, "open the parent's file", err)
			defer func() { _ = stray.Close() }()
			markerRead, marker, err := os.Pipe()
			testutil.FailErr(t, "open the outer engine's marker", err)
			defer func() { _, _ = markerRead.Close(), marker.Close() }()
			var strayID, markerID unix.Stat_t
			testutil.FailErr(t, "identify the parent's file", unix.Fstat(int(stray.Fd()), &strayID))
			testutil.FailErr(t, "identify the outer engine's marker", unix.Fstat(int(marker.Fd()), &markerID))
			script := filepath.Join(project, "held.py")
			testutil.FailErr(t, "write the reporting program", os.WriteFile(script, []byte(heldScript), 0o600))
			commandReport, shellReport := filepath.Join(project, "command.report"), filepath.Join(home, "shell.report")
			report := func(program, path string) string {
				return fmt.Sprintf("%s %s %s %d %d %d %d", program, script, path, strayID.Dev, strayID.Ino, markerID.Dev, markerID.Ino)
			}
			for _, profile := range []string{".zprofile", ".bash_profile", ".profile"} {
				testutil.FailErr(t, "write "+profile, os.WriteFile(filepath.Join(home, profile), []byte(report(python, shellReport)+"\n"), 0o600))
			}

			engine := startEngine(t, project, "external -- "+report("python3", commandReport), func(proc *exec.Cmd) {
				proc.Env = append(proc.Env, "HOME="+home, "LYCAON_SANDBOX="+mode.sandbox)
				proc.ExtraFiles = make([]*os.File, 498)
				for _, fd := range []int{3, 10, 50, 500} {
					proc.ExtraFiles[fd-3] = stray
				}
				proc.ExtraFiles[lineage.ChildFD-3] = marker
			})
			testutil.FailErr(t, "close the parent's file", stray.Close())
			submitPrompt(t, engine.baseURL, engine.apiToken, engine.sessionID, "run the command")
			runApprovedCommand(t, engine.baseURL, engine.apiToken, engine.sessionID, commandReport)

			for _, program := range []struct{ name, report, marker string }{
				{"login shell", shellReport, outerMarker},
				{"command", commandReport, mode.commandMarker},
			} {
				report, err := os.ReadFile(program.report)
				testutil.FailErr(t, "read the "+program.name+"'s report", err)
				if want := "\n" + program.marker + "\n"; string(report) != want {
					t.Errorf("the %s holds the parent's file and the outer marker at %q, want %q", program.name, report, want)
				}
			}
			holders := fileHolders(t, filepath.Join(home, "stray"))
			if !slices.Equal(holders, []int{engine.process.Pid}) {
				t.Errorf("processes %v hold the parent's file, want only the engine %d", holders, engine.process.Pid)
			}
		})
	}
}

// A shell hands pw logs a pipe by number for <(...).
func TestLogsReadsADescriptorTheShellHandsIt(t *testing.T) {
	testutil.SkipIfShort(t, "runs the real programs")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(filepath.Dir(sharedServeBin), "pw-logs"), "./cmd/pw-logs")
	build.Dir = smokeModuleRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the log viewer: %v: %s", err, out)
	}
	read, write, err := os.Pipe()
	testutil.FailErr(t, "open the shell's pipe", err)
	_, err = write.WriteString(`{"path":"/handed-over"}` + "\n")
	testutil.FailErr(t, "write the capture", err)
	testutil.FailErr(t, "end the capture", write.Close())
	defer func() { _ = read.Close() }()

	logs := exec.CommandContext(t.Context(), sharedServeBin, "logs", "http", "--json", "--file", "/dev/fd/63")
	logs.Env = append(os.Environ(), "LYCAON_CONFIG_DIR="+t.TempDir())
	logs.ExtraFiles = make([]*os.File, 61)
	logs.ExtraFiles[60] = read
	out, err := logs.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "/handed-over") {
		t.Fatalf("pw logs = %v: %s", err, out)
	}
}
