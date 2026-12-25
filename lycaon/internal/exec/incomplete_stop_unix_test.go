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
	"github.com/lycaon/lycaon/internal/osprocess"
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
// exit code and every error its caller gets.
var commandStarts = map[string]struct {
	run func(t *testing.T, run stoppedRun) (int, error)
	// also is what the caller has to learn beside the incomplete stop.
	also func(error) bool
	// clean is the code of a command whose shell exits with 0 on the stop. A
	// cancelled command has not succeeded, so its caller gets -1.
	clean int
	// unasked marks a command that is killed without a request to exit first, so
	// its shell has no code of its own.
	unasked bool
}{
	"cancelled": {clean: -1, run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() { run.started(); cancel() }()
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}},
	"timed out": {clean: -1, run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx := deadline{Context: t.Context(), done: make(chan struct{})}
		go func() { run.started(); close(ctx.done) }()
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}, also: func(err error) bool { var timeout *TimeoutError; return errors.As(err, &timeout) }},
	"cancelled and its output refused": {clean: -1, run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() { run.started(); cancel() }()
		run.opts.Redirect = &RedirectSpec{Stdout: testOutputTarget(filepath.Join(t.TempDir(), "out"), false), Commit: refuseOutput}
		return pipelineOutcome(RunPipeline(ctx, run.stages, run.opts))
	}, also: func(err error) bool { return errors.Is(err, errOutputRefused) }},
	"in the background": {clean: -1, run: func(t *testing.T, run stoppedRun) (int, error) {
		job, err := StartPipelineAsync(context.WithoutCancel(t.Context()), run.stages, run.opts, io.Discard, io.Discard)
		testutil.FailErr(t, "start", err)
		run.started()
		job.Kill()
		return pipelineOutcome(job.Wait())
	}},
	"in the background and its output refused": {clean: -1, run: func(t *testing.T, run stoppedRun) (int, error) {
		run.opts.Redirect = &RedirectSpec{Stdout: testOutputTarget(filepath.Join(t.TempDir(), "out"), false), Commit: refuseOutput}
		job, err := StartPipelineAsync(context.WithoutCancel(t.Context()), run.stages, run.opts, io.Discard, io.Discard)
		testutil.FailErr(t, "start", err)
		run.started()
		job.Kill()
		return pipelineOutcome(job.Wait())
	}, also: func(err error) bool { return errors.Is(err, errOutputRefused) }},
	"beside a stage that does not start": {run: func(t *testing.T, run stoppedRun) (int, error) {
		return pipelineOutcome(RunPipeline(t.Context(), brokenPipe(run.stages[0], &run, 0, refuseStage), run.opts))
	}, also: startRefused, unasked: true},
	"in a later group beside a stage that does not start": {run: func(t *testing.T, run stoppedRun) (int, error) {
		group := brokenPipe(run.stages[0], &run, 1, refuseStage)
		group[0].Connector = argv.ConnectorSeq
		return pipelineOutcome(RunPipeline(t.Context(), append([]Stage{{Name: "true"}}, group...), run.opts))
	}, also: startRefused, unasked: true},
	"cancelled while a later group starts": {run: func(t *testing.T, run stoppedRun) (int, error) {
		ctx, cancel := context.WithCancel(t.Context())
		group := brokenPipe(run.stages[0], &run, 1, func() error { cancel(); return ctx.Err() })
		group[0].Connector = argv.ConnectorSeq
		return pipelineOutcome(RunPipeline(ctx, append([]Stage{{Name: "true"}}, group...), run.opts))
	}, unasked: true},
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
	}, unasked: true},
}

var errStageRefused = errors.New("the stage may not start")

func refuseStage() error { return errStageRefused }

func startRefused(err error) bool { return errors.Is(err, errStageRefused) }

// brokenPipe adds a second stage, whose start ends as refuse says once the first
// one has started its program. leading stages start before them.
func brokenPipe(first Stage, run *stoppedRun, leading int, refuse func() error) []Stage {
	started, last := run.started, leading+1
	run.opts.Launch.RecordStart = func(osprocess.Incarnation) error {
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
//
//nolint:tparallel // It sets a process-wide config directory.
func TestStopEndsEveryProgramOrSaysThatItDidNot(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	// The program has a group of its own, so a group signal does not reach it, and
	// it holds no output of the command, whose drain has tests of its own.
	const start = `set -m; tail -f "$FAILS/ready" > "$FAILS/seen" 2>&1 & set +m; `
	shells := map[string]struct {
		script string
		code   int
	}{
		"exits with 0 on the stop": {`trap 'exit 0' TERM; ` + start + `wait`, 0},
		"has to be killed":         {start + `trap '' TERM HUP; while :; do sleep 0.05; done`, 137},
	}
	for _, way := range []string{stopRefused, stopIgnored, stopUnlisted, "stop-succeeds"} {
		for name, start := range commandStarts {
			for shell, end := range shells {
				if start.unasked && end.code != 0 {
					continue // killed at once, whatever its shell would do
				}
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
						want := end.code
						if want == 0 {
							want = start.clean
						}
						if !start.unasked && code != want {
							t.Errorf("exit code = %d, want %d", code, want)
						}
					})
				}
			}
		}
	}
}

// A program that is asked to end hears it once. What a program starts in answer, to
// clean up, does not hear it and finishes.
//
//nolint:tparallel // It sets a process-wide config directory.
func TestStopAsksAProgramOnce(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	for name, start := range commandStarts {
		if start.unasked {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			programs := []string{"in-the-group", "in-a-group-of-its-own", "the-shell"}
			const program = `trap 'echo asked >> $P.asked; sleep 0.2; exit' TERM; echo > $P.ready; while :; do sleep 0.01; done`
			testutil.FailErr(t, "write clean-up", os.WriteFile(filepath.Join(dir, "cleanup.sh"),
				[]byte("trap 'echo asked >> cleanup.asked' TERM; sleep 0.2; echo done > cleanup.done\n"), 0o600))
			_, _ = start.run(t, stoppedRun{
				stages: []Stage{{Name: "/bin/bash", Args: []string{"-c", `(P=in-the-group; ` + program + `) &
					set -m; (P=in-a-group-of-its-own; ` + program + `) & set +m
					trap 'echo asked >> the-shell.asked; sh cleanup.sh; wait; exit' TERM; echo > the-shell.ready; wait`}}},
				opts: ExecOpts{Launch: HostLaunch("stop test"), Dir: dir, Stdout: io.Discard, NoTimeout: true},
				started: func() {
					for _, name := range programs {
						testutil.WaitFor(t, name+" runs", func() bool { _, err := os.Stat(filepath.Join(dir, name+".ready")); return err == nil })
					}
				},
			})
			for _, name := range programs {
				heard, err := os.ReadFile(filepath.Join(dir, name+".asked"))
				testutil.FailErr(t, "read what "+name+" heard", err)
				if string(heard) != "asked\n" {
					t.Errorf("%s heard %q, want one request", name, heard)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "cleanup.asked")); err == nil {
				t.Error("the clean-up heard the request that it answers")
			}
			if _, err := os.Stat(filepath.Join(dir, "cleanup.done")); err != nil {
				t.Errorf("the clean-up did not finish: %v", err)
			}
		})
	}
}
