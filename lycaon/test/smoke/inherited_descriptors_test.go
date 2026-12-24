//go:build darwin || linux

package smoke_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// heldScript reports which of its descriptors are the file with the given
// device and inode, whatever their numbers.
const heldScript = `import os, sys
held = []
for fd in range(3, 1024):
    try:
        found = os.fstat(fd)
    except OSError:
        continue
    if (found.st_dev, found.st_ino) == (int(sys.argv[2]), int(sys.argv[3])):
        held.append(str(fd))
with open(sys.argv[1] + '.tmp', 'w') as report:
    report.write(' '.join(held))
os.rename(sys.argv[1] + '.tmp', sys.argv[1])
`

// The engine's parent leaves a file open at low and high numbers. The engine
// keeps it; the login shell it asks for PATH, the programs that run beside it
// and an agent's command never hold it, with the sandbox on and off.
func TestProgramsNeverHoldWhatTheEnginesParentLeftOpen(t *testing.T) {
	testutil.SkipIfShort(t, "starts the real engine")
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	for name, sandbox := range map[string]string{"sandboxed": "on", "unsandboxed": "off"} {
		t.Run(name, func(t *testing.T) {
			project, home := t.TempDir(), t.TempDir()
			stray, err := os.Create(filepath.Join(home, "stray"))
			testutil.FailErr(t, "open the parent's file", err)
			defer func() { _ = stray.Close() }()
			var identity unix.Stat_t
			testutil.FailErr(t, "identify the parent's file", unix.Fstat(int(stray.Fd()), &identity))
			script := filepath.Join(project, "held.py")
			testutil.FailErr(t, "write the reporting program", os.WriteFile(script, []byte(heldScript), 0o600))
			commandReport, shellReport := filepath.Join(project, "command.report"), filepath.Join(home, "shell.report")
			report := func(program, path string) string {
				return fmt.Sprintf("%s %s %s %d %d", program, script, path, identity.Dev, identity.Ino)
			}
			for _, profile := range []string{".zprofile", ".bash_profile", ".profile"} {
				testutil.FailErr(t, "write "+profile, os.WriteFile(filepath.Join(home, profile), []byte(report(python, shellReport)+"\n"), 0o600))
			}

			engine := startEngine(t, project, "external -- "+report("python3", commandReport), func(proc *exec.Cmd) {
				proc.Env = append(proc.Env, "HOME="+home, "LYCAON_SANDBOX="+sandbox)
				proc.ExtraFiles = make([]*os.File, 498)
				for _, fd := range []int{3, 10, 50, 500} {
					proc.ExtraFiles[fd-3] = stray
				}
			})
			testutil.FailErr(t, "close the parent's file", stray.Close())
			submitPrompt(t, engine.baseURL, engine.apiToken, engine.sessionID, "run the command")
			runApprovedCommand(t, engine.baseURL, engine.apiToken, engine.sessionID, commandReport)

			for program, path := range map[string]string{"login shell": shellReport, "command": commandReport} {
				held, err := os.ReadFile(path)
				testutil.FailErr(t, "read the "+program+"'s report", err)
				if strings.TrimSpace(string(held)) != "" {
					t.Errorf("the %s holds the parent's file at %s", program, held)
				}
			}
			holders := fileHolders(t, filepath.Join(home, "stray"))
			if !slices.Equal(holders, []int{engine.process.Pid}) {
				t.Errorf("processes %v hold the parent's file, want only the engine %d", holders, engine.process.Pid)
			}
		})
	}
}
