//go:build darwin || linux

package exec

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// serviceStarter is a python3 program that starts a service the way colima starts
// its host agent: two forks and a process group of its own, in the command's session.
// The service holds a lock for as long as it lives, keeps its output and writes to
// it whenever the file "say" appears.
// With stay the starter keeps running; otherwise it exits once the service is up.
func serviceStarter(dir string, stay bool) string {
	after := ""
	if stay {
		after = "while True:\n    time.sleep(1)\n"
	}
	return fmt.Sprintf(`import fcntl, os, time
os.chdir(%s)
middle = os.fork()
if middle == 0:
    os.setpgid(0, 0)
    if os.fork() == 0:
        held = os.open('lock', os.O_CREAT | os.O_RDWR, 0o600)
        fcntl.flock(held, fcntl.LOCK_EX)
        with open('service.tmp', 'w') as file:
            file.write(str(os.getpid()))
        os.rename('service.tmp', 'service.pid')
        while True:
            if os.path.exists('say'):
                os.write(1, b'said\n')
                os.rename('say', 'said')
            time.sleep(0.01)
    os._exit(0)
os.waitpid(middle, 0)
while not os.path.exists('service.pid'):
    time.sleep(0.01)
%s`, strconv.Quote(dir), after)
}

var agentCommandStarts = map[string]func(ctx context.Context, t *testing.T, stage Stage, opts ExecOpts){
	"in the foreground": func(ctx context.Context, _ *testing.T, stage Stage, opts ExecOpts) {
		_, _ = RunPipeline(ctx, []Stage{stage}, opts)
	},
	"before another stage": func(ctx context.Context, _ *testing.T, stage Stage, opts ExecOpts) {
		_, _ = RunPipeline(ctx, []Stage{stage, {Name: "cat"}}, opts)
	},
	"in the background": func(ctx context.Context, t *testing.T, stage Stage, opts ExecOpts) {
		job, err := StartPipelineAsync(context.WithoutCancel(ctx), []Stage{stage}, opts, io.Discard, io.Discard)
		testutil.FailErr(t, "start", err)
		defer context.AfterFunc(ctx, job.Kill)()
		_, _ = job.Wait()
	},
	"on a terminal": func(ctx context.Context, t *testing.T, stage Stage, opts ExecOpts) {
		terminal, err := StartPTY(context.WithoutCancel(ctx), stage.Name, stage.Args, PTYOpts{Launch: opts.Launch, Dir: opts.Dir, NoTimeout: true})
		testutil.FailErr(t, "start", err)
		defer context.AfterFunc(ctx, terminal.Kill)()
		go func() { _, _ = io.Copy(io.Discard, terminal) }()
		_ = terminal.Wait()
		_ = terminal.Close()
	},
	"as a process group": func(ctx context.Context, t *testing.T, stage Stage, opts ExecOpts) {
		cmd, cleanup, err := PrepareCommand(context.WithoutCancel(ctx), stage.Name, stage.Args, opts)
		testutil.FailErr(t, "prepare", err)
		defer cleanup()
		group, err := StartInOwnGroup(context.WithoutCancel(ctx), cmd)
		testutil.FailErr(t, "start", err)
		defer context.AfterFunc(ctx, group.Stop)()
		_ = group.Wait()
	},
}

func serviceCommand(t *testing.T, sandboxed, stay bool) (Stage, ExecOpts, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	testutil.FailErr(t, "find python3", err)
	dir := t.TempDir()
	box := &confine.Confinement{Roots: []string{dir}, HostExecution: !sandboxed, Network: confine.NetworkDirectIP}
	if sandboxed {
		box.Network = confine.NetworkDeny
	}
	launch := AgentLaunch(LaunchAgentCommand, "service fixture", box).WithPathAuthority(confine.NativeLaunchPaths(dir))
	return Stage{Name: python, Args: []string{"-c", serviceStarter(dir, stay)}}, ExecOpts{Launch: launch, Dir: dir, NoTimeout: true}, dir
}

// A service started without a sandbox goes on when its command ends by itself,
// and with it the output it kept. Stopping the command ends the service too, and
// so does the end of a sandboxed command.
//
//nolint:tparallel // It sets a process-wide config directory.
func TestAServiceOutlivesOnlyAnUnsandboxedCommandThatEndsByItself(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for how, start := range agentCommandStarts {
		for _, sandboxed := range []bool{false, true} {
			for _, stopped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/sandboxed %t/stopped %t", how, sandboxed, stopped), func(t *testing.T) {
					t.Parallel()
					stage, opts, dir := serviceCommand(t, sandboxed, stopped)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					ended := make(chan struct{})
					go func() { defer close(ended); start(ctx, t, stage, opts) }()
					pidFile := filepath.Join(dir, "service.pid")
					if sandboxed {
						// A namespace has its own process IDs, so the service is known by its work.
						testutil.WaitFor(t, "the service starts", func() bool { return exists(pidFile) })
						if stopped {
							cancel()
						}
						<-ended
						awaitUnlocked(t, dir)
						return
					}
					pid := waitForPIDFile(t, pidFile)
					service, known := osprocess.IncarnationOf(pid)
					t.Cleanup(func() {
						if known && service.Alive() {
							_ = syscall.Kill(pid, syscall.SIGKILL)
						}
					})
					if stopped {
						cancel()
					}
					<-ended
					if stopped {
						waitForProcessGone(t, pid)
						return
					}
					if how == "on a terminal" {
						if !service.Alive() {
							t.Fatal("the service ended with its command")
						}
						return // its output went with the terminal
					}
					for range 2 {
						testutil.FailErr(t, "ask the service to write", os.WriteFile(filepath.Join(dir, "say"), nil, 0o600))
						testutil.WaitFor(t, "the service writes", func() bool { return exists(filepath.Join(dir, "said")) || !service.Alive() })
						if !service.Alive() {
							t.Fatal("the service ended after its command")
						}
						testutil.FailErr(t, "reset", os.Remove(filepath.Join(dir, "said")))
					}
				})
			}
		}
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// awaitUnlocked waits until the kernel has released the service's lock.
func awaitUnlocked(t *testing.T, dir string) {
	t.Helper()
	testutil.WaitFor(t, "the service ends", func() bool {
		file, err := os.Open(filepath.Join(dir, "lock")) // #nosec G304 -- the fixture's own file
		testutil.FailErr(t, "open the service's lock", err)
		defer func() { _ = file.Close() }()
		return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
	})
}

// A later stage of the same program finds the service that an earlier one started.
func TestALaterStageFindsTheServiceAnEarlierOneStarted(t *testing.T) {
	stage, opts, dir := serviceCommand(t, false, false)
	pidFile := filepath.Join(dir, "service.pid")
	t.Cleanup(func() {
		if exists(pidFile) {
			_ = syscall.Kill(waitForPIDFile(t, pidFile), syscall.SIGKILL)
		}
	})
	result, err := RunPipeline(t.Context(), []Stage{
		stage,
		{Name: "tail", Args: []string{"-5"}},
		{Name: "/bin/sh", Args: []string{"-c", `kill -0 "$(cat service.pid)"`}, Connector: argv.ConnectorAnd},
	}, opts)
	testutil.FailErr(t, "run the program", err)
	if result.ExitCode != 0 || len(result.Stages) != 3 || result.Stages[2].Skipped {
		t.Fatalf("the later stage did not find the service: %+v", result)
	}
}

// The service is nobody's once its command has ended, so it also outlives the engine.
func TestAServiceOutlivesTheEngine(t *testing.T) {
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	testutil.FailErr(t, "start the companion", StartReaper(self, ReaperCommand))
	stage, opts, dir := serviceCommand(t, false, false)
	_, err = RunPipeline(t.Context(), []Stage{stage}, opts)
	testutil.FailErr(t, "run the command", err)
	pid := waitForPIDFile(t, filepath.Join(dir, "service.pid"))
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	// The companion settles what it still tracks before its replacement takes over.
	testutil.FailErr(t, "replace the companion", StartReaper(self, ReaperCommand))
	if !osprocess.Alive(pid) {
		t.Fatal("the service ended with the engine's companion")
	}
}

// The result names the service only when the host ended it.
func TestAResultNamesTheServiceThatTheHostEnded(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for _, sandboxed := range []bool{false, true} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("sandboxed %t/stopped %t", sandboxed, stopped), func(t *testing.T) {
				stage, opts, dir := serviceCommand(t, sandboxed, stopped)
				pidFile := filepath.Join(dir, "service.pid")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stopped {
					go func() {
						testutil.WaitFor(t, "the service starts", func() bool { return exists(pidFile) })
						cancel()
					}()
				}
				result, err := RunPipeline(ctx, []Stage{stage}, opts)
				if result == nil {
					t.Fatalf("no result: %v", err)
				}
				left := !sandboxed && !stopped
				if left {
					t.Cleanup(func() { _ = syscall.Kill(waitForPIDFile(t, pidFile), syscall.SIGKILL) })
				}
				if ended := result.SettledProcesses; left != (ended.Count == 0) || left != (len(ended.Names) == 0) {
					t.Errorf("the result tells of %+v", ended)
				}
			})
		}
	}
}

// A stop that arrives once the command has ended by itself changes nothing, and the
// result says so. The service still has the command's output open.
func TestAStopAfterTheCommandsOwnEndIsNoInterruption(t *testing.T) {
	stage, opts, dir := serviceCommand(t, false, false)
	pidFile := filepath.Join(dir, "service.pid")
	run, err := StartPipelineAsync(t.Context(), []Stage{stage}, opts, io.Discard, io.Discard)
	testutil.FailErr(t, "start", err)
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	guard := run.run.live[0].guard
	testutil.WaitFor(t, "the command ends", func() bool { left, _ := guard.leftRunning(); return left })
	run.Kill()
	result, err := run.Wait()
	testutil.FailErr(t, "wait", err)
	if result.Interrupted != nil || !result.EndedByItself || result.ExitCode != 0 || !result.OutputLeftOpen || result.SettledProcesses.Count != 0 {
		t.Errorf("the result is %+v", result)
	}
	if !osprocess.Alive(pid) {
		t.Error("the late stop ended the service")
	}
}
