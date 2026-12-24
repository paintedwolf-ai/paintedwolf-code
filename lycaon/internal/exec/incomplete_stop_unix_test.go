//go:build darwin || linux

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// stoppedRun is one command whose stop fails. Its shell has started a program,
// which the test learns from started.
type stoppedRun struct {
	stages  []Stage
	opts    ExecOpts
	started func()
}

// deadline is a context that ends the way a deadline does, when the test says so.
type deadline struct {
	context.Context
	done chan struct{}
}

func (d deadline) Done() <-chan struct{} { return d.done }
func (d deadline) Err() error {
	select {
	case <-d.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

var errOutputRefused = errors.New("the output file takes no output")

func refuseOutput(context.Context, fseffect.Location, io.Reader, bool) error { return errOutputRefused }

// commandStarts are the ways to start a command and to stop it. Each returns the
// exit code, or -1 where the command has none, and every error its caller gets.
var commandStarts = map[string]struct {
	run func(t *testing.T, run stoppedRun) (int, error)
	// also is what the caller has to learn beside the incomplete stop.
	also func(error) bool
	// broken marks a command that is ended because it did not start completely.
	broken bool
}{
	"cancelled": {run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() { run.started(); cancel() }()
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}},
	"timed out": {run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx := deadline{Context: t.Context(), done: make(chan struct{})}
		go func() { run.started(); close(ctx.done) }()
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}, also: func(err error) bool { var timeout *TimeoutError; return errors.As(err, &timeout) }},
	"cancelled and its output refused": {run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() { run.started(); cancel() }()
		run.opts.Redirect = &RedirectSpec{Stdout: testOutputTarget(filepath.Join(t.TempDir(), "out"), false), Commit: refuseOutput}
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}, also: func(err error) bool { return errors.Is(err, errOutputRefused) }},
	"in the background": {run: func(t *testing.T, run stoppedRun) (int, error) {
		job, err := StartPipelineAsync(context.WithoutCancel(t.Context()), run.stages, run.opts, io.Discard, io.Discard)
		testutil.FailErr(t, "start", err)
		run.started()
		job.Kill()
		return pipelineOutcome(job.Wait())
	}},
	"in the background and its output refused": {run: func(t *testing.T, run stoppedRun) (int, error) {
		run.opts.Redirect = &RedirectSpec{Stdout: testOutputTarget(filepath.Join(t.TempDir(), "out"), false), Commit: refuseOutput}
		job, err := StartPipelineAsync(context.WithoutCancel(t.Context()), run.stages, run.opts, io.Discard, io.Discard)
		testutil.FailErr(t, "start", err)
		run.started()
		job.Kill()
		return pipelineOutcome(job.Wait())
	}, also: func(err error) bool { return errors.Is(err, errOutputRefused) }},
	"beside a stage that does not start": {run: func(t *testing.T, run stoppedRun) (int, error) {
		return pipelineOutcome(RunPipeline(t.Context(), brokenPipe(run.stages[0], &run, 0, refuseStage), run.opts))
	}, also: startRefused, broken: true},
	"in a later group beside a stage that does not start": {run: func(t *testing.T, run stoppedRun) (int, error) {
		group := brokenPipe(run.stages[0], &run, 1, refuseStage)
		group[0].Connector = argv.ConnectorSeq
		return pipelineOutcome(RunPipeline(t.Context(), append([]Stage{{Name: "true"}}, group...), run.opts))
	}, also: startRefused, broken: true},
	"cancelled while a later group starts": {run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		group := brokenPipe(run.stages[0], &run, 1, func() error { cancel(); return ctx.Err() })
		group[0].Connector = argv.ConnectorSeq
		return pipelineOutcome(RunPipeline(ctx, append([]Stage{{Name: "true"}}, group...), run.opts))
	}, broken: true},
	"on a terminal": {run: func(t *testing.T, run stoppedRun) (int, error) {
		terminal, err := StartPTY(context.WithoutCancel(t.Context()), run.stages[0].Name, run.stages[0].Args,
			PTYOpts{Launch: run.opts.Launch, Dir: run.opts.Dir, InlineEnv: run.opts.InlineEnv, NoTimeout: true})
		testutil.FailErr(t, "start", err)
		go func() { _, _ = io.Copy(io.Discard, terminal) }()
		run.started()
		first := make(chan error, 1)
		go func() { first <- terminal.Close() }()
		err = terminal.Close()
		if other := <-first; errors.Is(other, ErrStopIncomplete) != errors.Is(err, ErrStopIncomplete) {
			t.Errorf("two callers that closed the terminal got %v and %v", err, other)
		}
		return exitCodeFromWait(terminal.Wait()), err
	}},
	"as a process group": {run: func(t *testing.T, run stoppedRun) (int, error) {
		cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), run.stages[0].Name, run.stages[0].Args, run.opts)
		testutil.FailErr(t, "prepare", err)
		defer cleanup()
		group, err := StartInOwnGroup(t.Context(), cmd)
		testutil.FailErr(t, "start", err)
		run.started()
		group.Stop()
		return -1, group.Wait()
	}},
}

var errStageRefused = errors.New("the stage may not start")

func refuseStage() error { return errStageRefused }

func startRefused(err error) bool { return errors.Is(err, errStageRefused) }

// brokenPipe adds a second stage, whose start ends as refuse says once the first
// one has started its program. leading stages start before them.
func brokenPipe(first Stage, run *stoppedRun, leading int, refuse func() error) []Stage {
	started, last := run.started, leading+1
	run.opts.Launch.RecordStart = func(int) error {
		if last--; last >= 0 {
			return nil
		}
		started()
		return refuse()
	}
	return []Stage{first, {Name: "true"}}
}

func pipelineOutcome(result *PipelineResult, err error) (int, error) {
	if result == nil {
		return -1, err
	}
	for _, stage := range result.Stages {
		if !stage.Skipped && stage.ExitCode != nil && stage.Command != "true" {
			return *stage.ExitCode, err
		}
	}
	return result.ExitCode, err
}

// A stop ends every program of a command or says that it did not, however the
// command was started and whatever keeps the stop from doing it. Beside that its
// caller learns the shell's own exit code and every other failure.
func TestStopEndsEveryProgramOrSaysThatItDidNot(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	// The program has a group of its own, so a group signal does not reach it.
	const start = `set -m; tail -f "$FAILS/ready" > "$FAILS/seen" & set +m; `
	shells := map[string]struct {
		script string
		code   int
	}{
		"exits with 0 on the stop": {`trap 'exit 0' TERM; ` + start + `wait`, 0},
		"exits with 3 on the stop": {`trap 'exit 3' TERM; ` + start + `wait`, 3},
		"has to be killed":         {start + `trap '' TERM HUP; while :; do sleep 0.05; done`, 137},
	}
	for _, way := range []string{stopRefused, stopIgnored, stopUnlisted, "stop-succeeds"} {
		for name, start := range commandStarts {
			for shell, end := range shells {
				for _, sandboxed := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/the shell %s/sandboxed %t", way, name, shell, sandboxed), func(t *testing.T) {
						t.Parallel()
						dir := filepath.Join(t.TempDir(), way)
						testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
						testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "ready"), []byte("ready\n"), 0o600))
						t.Cleanup(func() {
							for _, pid := range processesNaming(t, dir) {
								_ = syscall.Kill(pid, syscall.SIGKILL)
							}
						})
						launch := HostLaunch("stop test")
						if sandboxed {
							box := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
							launch = AgentLaunch(LaunchAgentCommand, "stop test", box).WithPathAuthority(confine.NativeLaunchPaths(dir))
						}
						code, err := start.run(t, stoppedRun{
							stages: []Stage{{Name: "/bin/bash", Args: []string{"-c", end.script}}},
							opts:   ExecOpts{Launch: launch, Dir: dir, InlineEnv: map[string]string{"FAILS": dir}, Stdout: io.Discard, NoTimeout: true},
							started: func() {
								testutil.WaitFor(t, "the program runs", func() bool {
									seen, err := os.ReadFile(filepath.Join(dir, "seen"))
									return err == nil && len(seen) > 0
								})
							},
						})
						left, told := processesNaming(t, dir), errors.Is(err, ErrStopIncomplete)
						if len(left) > 0 && !told {
							t.Errorf("processes %v were left running and the stop reported %v", left, err)
						}
						// A sandbox can end programs that its stop did not.
						if want := way != "stop-succeeds"; !sandboxed && told != want {
							t.Errorf("the stop reported %v, want it incomplete: %t", err, want)
						}
						if way == "stop-succeeds" && (told || len(left) > 0) {
							t.Errorf("a stop that nothing hinders reported %v and left %v", err, left)
						}
						if start.also != nil && !start.also(err) {
							t.Errorf("the caller got only %v", err)
						}
						if code >= 0 && !start.broken && code != end.code {
							t.Errorf("exit code = %d, want the shell's own %d", code, end.code)
						}
					})
				}
			}
		}
	}
}

// A program that is asked to end hears it once.
func TestStopAsksAProgramOnce(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for name, start := range commandStarts {
		if start.broken || name == "as a process group" {
			continue // ended without being asked
		}
		for _, sandboxed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/sandboxed %t", name, sandboxed), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				launch := HostLaunch("stop test")
				if sandboxed {
					box := &confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny}
					launch = AgentLaunch(LaunchAgentCommand, "stop test", box).WithPathAuthority(confine.NativeLaunchPaths(dir))
				}
				asked := filepath.Join(dir, "asked")
				const program = `trap 'echo asked >> asked; sleep 0.2; exit' TERM; echo > ready; while :; do sleep 0.01; done`
				_, _ = start.run(t, stoppedRun{
					stages: []Stage{{Name: "/bin/bash", Args: []string{"-c", `set -m; (` + program + `) & set +m; trap 'wait; exit' TERM; wait`}}},
					opts:   ExecOpts{Launch: launch, Dir: dir, Stdout: io.Discard, NoTimeout: true},
					started: func() {
						testutil.WaitFor(t, "the program runs", func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil })
					},
				})
				heard, err := os.ReadFile(asked)
				testutil.FailErr(t, "read what the program heard", err)
				if string(heard) != "asked\n" {
					t.Fatalf("the program heard %q, want one request", heard)
				}
			})
		}
	}
}
