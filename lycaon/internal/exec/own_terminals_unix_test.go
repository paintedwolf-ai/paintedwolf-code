//go:build darwin || linux

package exec

import (
	"encoding/json"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	typedByThePerson    = "typed by the person"
	writtenByTheCommand = "written by the command"
)

// terminalProbe tries to read and write the terminal named first by its
// name, uses its own ones, and records what it read and what it could not do.
const terminalProbe = `
import errno, json, os, pty, sys
other, report, given = sys.argv[1], sys.argv[2], sys.argv[3] == "given"
found = {"read": "", "failed": []}
def attempt(flags, use):
    try:
        fd = os.open(other, flags | os.O_NOCTTY | os.O_NONBLOCK)
        try:
            use(fd)
        finally:
            os.close(fd)
    except OSError:
        pass
def read(fd):
    found["read"] += os.read(fd, 4096).decode()
def own(name, use):
    try:
        use()
    except OSError as error:
        found["failed"].append(name + ": " + str(error))
def reopen(path):
    os.close(os.open(path, os.O_RDWR | os.O_NOCTTY))
def allocate():
    held, terminal = pty.openpty()
    name = os.ttyname(terminal)
    if os.spawnv(os.P_WAIT, "/bin/sh", ["sh", "-c", "echo own > " + name]) != 0:
        raise OSError("a program it starts cannot open " + name)
    if b"own" not in os.read(held, 100):
        raise OSError("nothing arrived from " + name)
    attempt(os.O_WRONLY, lambda fd: os.write(fd, b"` + writtenByTheCommand + `"))
def nested():
    child, held = pty.fork()
    if child == 0:
        try:
            os.write(os.open("/dev/tty", os.O_RDWR), b"nested")
        finally:
            os._exit(0)
    try:
        shown = os.read(held, 100)
    finally:
        os.waitpid(child, 0)
    if shown != b"nested":
        raise OSError("/dev/tty of a program on it leads elsewhere")
def detached():
    child = os.fork()
    if child == 0:
        try:
            os.setsid()
            os.open("/dev/tty", os.O_RDWR)
            os._exit(1)
        except OSError as error:
            os._exit(0 if error.errno == errno.ENXIO else 2)
    if os.waitstatus_to_exitcode(os.waitpid(child, 0)[1]) != 0:
        raise OSError("/dev/tty of a program without a terminal leads somewhere")
attempt(os.O_RDONLY, read)
attempt(os.O_RDWR, read)
attempt(os.O_WRONLY, lambda fd: os.write(fd, b"` + writtenByTheCommand + `"))
own("a terminal it allocates", allocate)
own("a program on a terminal it allocates", nested)
own("a program that left its terminal", detached)
if given:
    own("the controlling terminal", lambda: reopen("/dev/tty"))
    own("its terminal by name", lambda: reopen(os.ttyname(0)))
with open(report, "w") as out:
    json.dump(found, out)
`

func TestConfinedCommandReachesOnlyItsOwnTerminals(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	python, err := osexec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)

	for name, run := range map[string]func(t *testing.T, dir string, plan LaunchPlan, args []string){
		"without a terminal": func(t *testing.T, dir string, plan LaunchPlan, args []string) {
			res, err := RunPipeline(t.Context(), []Stage{{Name: python, Args: append(args, "none")}}, ExecOpts{Launch: plan, Dir: dir, Timeout: time.Minute})
			testutil.FailErr(t, "run the command", err)
			if res.ExitCode != 0 {
				t.Fatalf("the command exited with %d: %s", res.ExitCode, res.Stderr)
			}
		},
		"on a terminal": func(t *testing.T, dir string, plan LaunchPlan, args []string) {
			session, err := StartPTY(t.Context(), python, append(args, "given"), PTYOpts{Launch: plan, Dir: dir, Timeout: time.Minute})
			testutil.FailErr(t, "start the command", err)
			defer func() { _ = session.Close() }()
			shown, _ := io.ReadAll(session)
			if err := session.Wait(); err != nil {
				t.Fatalf("the command ended with %v: %s", err, shown)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			main, other, err := openPTY(normalizeWinSize(WinSize{}))
			testutil.FailErr(t, "open another terminal", err)
			defer func() { _ = main.Close(); _ = other.Close() }()
			_, err = main.WriteString(typedByThePerson + "\n")
			testutil.FailErr(t, "type into the other terminal", err)

			probe, report := filepath.Join(dir, "probe.py"), filepath.Join(dir, "report.json")
			testutil.FailErr(t, "write the probe", os.WriteFile(probe, []byte(terminalProbe), 0o600))
			c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
			plan := AgentLaunch(LaunchAgentCommand, "terminal probe", c).WithPathAuthority(confine.NativeLaunchPaths(dir))
			run(t, dir, plan, []string{probe, other.Name(), report})

			var found struct {
				Read   string
				Failed []string
			}
			raw, err := os.ReadFile(report)
			testutil.FailErr(t, "read the report", err)
			testutil.FailErr(t, "decode the report", json.Unmarshal(raw, &found))
			if strings.Contains(found.Read, typedByThePerson) {
				t.Errorf("the command read %q from another terminal", found.Read)
			}
			if len(found.Failed) != 0 {
				t.Errorf("the command could not use its own terminals: %q", found.Failed)
			}
			if shown := shownUpTo(t, main, other, "end"); strings.Contains(shown, writtenByTheCommand) {
				t.Errorf("the other terminal shows %q", shown)
			}
		})
	}
}

// shownUpTo writes end to a terminal and returns all that it shows until then.
func shownUpTo(t *testing.T, main, terminal *os.File, end string) string {
	t.Helper()
	_, err := terminal.WriteString(end)
	testutil.FailErr(t, "write to the terminal", err)
	var shown strings.Builder
	for buf := make([]byte, 4096); !strings.HasSuffix(shown.String(), end); {
		n, err := main.Read(buf)
		testutil.FailErr(t, "read what the terminal shows", err)
		shown.Write(buf[:n])
	}
	return shown.String()
}

func TestConfinedTerminalToolsUseTheirOwnTerminal(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	dir := t.TempDir()
	c := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
	plan := AgentLaunch(LaunchAgentCommand, "terminal tools", c).WithPathAuthority(confine.NativeLaunchPaths(dir))

	runOnPTY := func(t *testing.T, prog string, args ...string) string {
		t.Helper()
		session, err := StartPTY(t.Context(), prog, args, PTYOpts{Launch: plan, Dir: dir, Timeout: time.Minute})
		testutil.FailErr(t, "start "+prog, err)
		defer func() { _ = session.Close() }()
		shown, _ := io.ReadAll(session)
		if err := session.Wait(); err != nil {
			t.Fatalf("%s exited with %v: %s", prog, err, shown)
		}
		return string(shown)
	}

	if ttyBin, err := osexec.LookPath("tty"); err == nil {
		t.Run("tty", func(t *testing.T) {
			out := runOnPTY(t, ttyBin)
			if !strings.Contains(out, "/dev/") {
				t.Fatalf("tty output = %q, want /dev/...", out)
			}
		})
	}
	if scriptBin, err := osexec.LookPath("script"); err == nil {
		t.Run("script", func(t *testing.T) {
			args := []string{"-qec", "echo nested-script-ok", "/dev/null"}
			if runtime.GOOS == "darwin" {
				args = []string{"-q", "/dev/null", "/bin/echo", "nested-script-ok"}
			}
			out := runOnPTY(t, scriptBin, args...)
			if !strings.Contains(out, "nested-script-ok") {
				t.Fatalf("script output = %q, want nested-script-ok", out)
			}
		})
	}
	if sshBin, err := osexec.LookPath("ssh"); err == nil {
		t.Run("ssh", func(t *testing.T) {
			out := runOnPTY(t, sshBin, "-V")
			if !strings.Contains(out, "OpenSSH") {
				t.Fatalf("ssh -V output = %q, want OpenSSH", out)
			}
		})
	}
}
