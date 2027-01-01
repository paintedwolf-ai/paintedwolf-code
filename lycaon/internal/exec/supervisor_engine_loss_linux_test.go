//go:build linux

package exec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

const engineLossModeEnv = "PW_TEST_ENGINE_LOSS_MODE"
const engineLossDirEnv = "PW_TEST_ENGINE_LOSS_DIR"

func TestEngineLossFixtureProcess(t *testing.T) {
	mode := os.Getenv(engineLossModeEnv)
	if mode == "" {
		return
	}
	dir := os.Getenv(engineLossDirEnv)
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "locate engine loss fixture runtime", err)
	box := &confine.Confinement{HostExecution: true, Roots: []string{dir}, Network: confine.NetworkDirectIP}
	if mode == "confined" {
		if !confine.Available() {
			caps, _ := confine.LinuxCapabilities()
			t.Fatalf("engine loss fixture requires applied confinement: %+v", caps)
		}
		box = &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride}
	}
	script := testutil.DetachedDaemonScript(filepath.Join(dir, "daemon.pid"), true)
	cmd, cleanup, err := PrepareCommand(context.Background(), python, []string{"-c", script}, ExecOpts{
		Launch: AgentLaunch(LaunchAgentCommand, "engine loss fixture", box).WithPathAuthority(confine.NativeLaunchPaths(dir)), Dir: dir,
	})
	testutil.FailErr(t, "prepare owned engine loss command", err)
	defer cleanup()
	testutil.FailErr(t, "run owned engine loss command", RunInOwnGroup(context.Background(), cmd))
}

func TestSupervisorEngineSIGKILLRemovesOnlyItsOwnCommands(t *testing.T) {
	other, otherCleanup, otherPath := supervisedDaemonCommand(t)
	defer otherCleanup()
	testutil.FailErr(t, "start unrelated command", StartPreparedWith(t.Context(), other, other.Start, TrackProcessGroup))
	otherPID := waitForPIDFile(t, otherPath)
	unrelated, ok := osprocess.IncarnationOf(otherPID)
	if !ok {
		t.Fatal("unrelated command disappeared before the fixture")
	}
	defer func() { otherCleanup(); _ = other.Wait() }()
	self, err := os.Executable()
	testutil.FailErr(t, "engine fixture executable", err)
	for _, mode := range []string{"host_execution", "confined"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			engine := exec.CommandContext(t.Context(), self, "-test.run=^TestEngineLossFixtureProcess$")
			engine.Env = append(os.Environ(), engineLossModeEnv+"="+mode, engineLossDirEnv+"="+dir)
			var output bytes.Buffer
			engine.Stdout, engine.Stderr = &output, &output
			testutil.FailErr(t, "start fixture engine", engine.Start())
			done := make(chan struct{})
			go func() { _ = engine.Wait(); close(done) }()
			defer func() { _ = engine.Process.Kill(); <-done }()
			// The daemon's PID is namespace-local; ownership comes from this engine's host tree.
			awaitEngineDaemon(t, filepath.Join(dir, "daemon.pid"), engine, done, &output)
			owned, err := osprocess.Descendants(engine.Process.Pid)
			testutil.FailErr(t, "list the engine's processes", err)
			if len(owned) < 2 {
				t.Fatalf("engine owned only %d processes before SIGKILL", len(owned))
			}
			defer killFixtureDescendants(owned)
			testutil.FailErr(t, "SIGKILL fixture engine", engine.Process.Kill())
			<-done
			status := engine.ProcessState.Sys().(syscall.WaitStatus)
			if !status.Signaled() || status.Signal() != syscall.SIGKILL {
				t.Fatalf("engine exit status = %v, want SIGKILL", status)
			}
			waitForFixtureDescendantsGone(t, owned)
			if !unrelated.Alive() {
				t.Fatal("engine loss affected an unrelated command")
			}
		})
	}
}

// Without an engine nobody hears what a supervisor could not end. It stays until
// that has ended, and the companion keeps the directories as long as it does. So it
// does when the engine goes before it has taken the supervisor's last report.
func TestSupervisorOutlivesEveryProgramOnceTheEngineIsGone(t *testing.T) {
	t.Parallel()
	const program = `echo $$; exec tail -f "$FAILS/ready"`
	for name, script := range map[string]string{
		"a program with a session of its own": "setsid sh -c '" + program + "' & wait",
		"the command itself":                  program,
	} {
		for _, fault := range []struct {
			way      string
			reported bool
		}{{way: stopRefused}, {way: stopIgnored}, {way: stopRefused, reported: true}} {
			way := fault.way
			t.Run(fmt.Sprintf("%s/%s/after its report %t", name, way, fault.reported), func(t *testing.T) {
				t.Parallel()
				dir, scratch := filepath.Join(t.TempDir(), way), filepath.Join(t.TempDir(), "scratch")
				testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
				testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600))
				target := exec.Command("sh", "-c", script)
				target.Env = append(os.Environ(), "FAILS="+dir)
				cmd, cleanup, err := superviseCommand(target, func() {}, ProcessPriorityNormal)
				testutil.FailErr(t, "supervise", err)
				defer cleanup()
				out, err := cmd.StdoutPipe()
				testutil.FailErr(t, "pipe the command's output", err)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				testutil.FailErr(t, "start supervisor", cmd.Start())
				value, _ := supervisorStarts.LoadAndDelete(cmd)
				start := value.(supervisorStart)
				testutil.FailErr(t, "close the supervisor's end of its reports", start.write.Close())
				reports := json.NewDecoder(start.read)
				testutil.FailErr(t, "launch", reports.Decode(&supervisorLaunchResult{}))
				supervisor, ok := osprocess.IncarnationOf(cmd.Process.Pid)
				lines := bufio.NewScanner(out)
				if !ok || !lines.Scan() {
					t.Fatal("the command started no program")
				}
				pid, err := strconv.Atoi(lines.Text())
				testutil.FailErr(t, "read the program's pid", err)
				testutil.WaitFor(t, "the program runs", func() bool { return bytes.Contains(processArguments(pid), []byte(way)) })
				inc, ok := osprocess.IncarnationOf(pid)
				if !ok {
					t.Fatal("the program is gone before the engine is")
				}
				defer func() { _ = procsignal.Signal(inc, syscall.SIGKILL) }()

				if fault.reported {
					testutil.FailErr(t, "tell the supervisor to end", cmd.Process.Signal(syscall.SIGUSR2))
					if _, left := supervisorLeft(reports); !slices.Contains(leftPrograms(left), inc) {
						t.Fatalf("the supervisor reported %v", left)
					}
				}
				cleanup() // the engine's end of the lifetime pipe closes
				reapLines(fmt.Sprintf("+s%d:%d\n", supervisor.PID, supervisor.Start), "+d"+scratch+"\n")
				if _, err := os.Stat(scratch); err != nil {
					t.Errorf("the directory went while the program ran: %v", err)
				}
				testutil.FailErr(t, "end the program", procsignal.Signal(inc, syscall.SIGKILL))
				_ = cmd.Wait() // returns only if the supervisor ends as well
			})
		}
	}
}

// A record can name a supervisor that is still at work. It ends its programs by
// itself, those with a session of their own too, and so the end asks it.
func TestARecordedSupervisorEndsItsOwnPrograms(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"plain", stopRefused} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), way)
			testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
			target := exec.Command("sh", "-c", `setsid sh -c 'echo $$; exec tail -f "$FILE"' & wait`)
			target.Env = append(os.Environ(), "FILE="+filepath.Join(dir, "file"))
			cmd, cleanup, err := superviseCommand(target, func() {}, ProcessPriorityNormal)
			testutil.FailErr(t, "supervise", err)
			defer cleanup()
			out, err := cmd.StdoutPipe()
			testutil.FailErr(t, "pipe the command's output", err)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			testutil.FailErr(t, "start supervisor", cmd.Start())
			_, _, err = supervisorLaunch(cmd)
			testutil.FailErr(t, "launch", err)
			supervisor, ok := osprocess.IncarnationOf(cmd.Process.Pid)
			lines := bufio.NewScanner(out)
			if !ok || !lines.Scan() {
				t.Fatal("the command started no program")
			}
			pid, err := strconv.Atoi(lines.Text())
			testutil.FailErr(t, "read the program's pid", err)
			testutil.WaitFor(t, "the program runs", func() bool { return bytes.Contains(processArguments(pid), []byte(way)) })
			program, ok := osprocess.IncarnationOf(pid)
			if !ok {
				t.Fatal("the program ended at once")
			}
			defer func() { _ = procsignal.Signal(program, syscall.SIGKILL) }()
			ends := way == "plain"
			if !ends {
				cleanup() // with an engine there it would report the program and go
			}
			waited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(waited) }()

			err = EndRecorded(supervisor)
			if errors.Is(err, ErrStopIncomplete) == ends || program.Phase().MayRun() == ends {
				t.Errorf("the end returned %v and the program runs: %t, want all ended: %t", err, program.Phase().MayRun(), ends)
			}
			testutil.FailErr(t, "end the program", ignoreEnded(procsignal.Signal(program, syscall.SIGKILL)))
			testutil.AwaitClosed(t, "the supervisor ends", waited)
			testutil.FailErr(t, "end again", EndRecorded(supervisor))
		})
	}
}

func ignoreEnded(err error) error {
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func awaitEngineDaemon(t *testing.T, path string, engine *exec.Cmd, done <-chan struct{}, output *bytes.Buffer) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-done:
			t.Fatalf("fixture engine exited before daemon readiness: %v; %s", engine.ProcessState, output.String())
		case <-deadline.C:
			_ = engine.Process.Kill()
			<-done
			t.Fatalf("fixture engine never published daemon readiness: %s", output.String())
		case <-poll.C:
			raw, err := os.ReadFile(path)
			if err == nil {
				if pid, err := strconv.Atoi(string(raw)); err == nil && pid > 0 {
					return
				}
			}
		}
	}
}

func waitForFixtureDescendantsGone(t testing.TB, owned []osprocess.Incarnation) {
	t.Helper()
	testutil.WaitFor(t, "the engine-owned processes exit", func() bool {
		return !slices.ContainsFunc(owned, func(inc osprocess.Incarnation) bool { return inc.Phase() != osprocess.PhaseGone })
	})
}

func killFixtureDescendants(owned []osprocess.Incarnation) {
	for _, inc := range owned {
		_ = procsignal.Signal(inc, syscall.SIGKILL)
	}
}
