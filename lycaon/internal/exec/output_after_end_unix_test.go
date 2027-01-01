//go:build darwin || linux

package exec

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

const shortWait = 50 * time.Millisecond

// floodingCommand leaves a program behind that writes without pause.
func floodingCommand(t *testing.T) (Stage, ExecOpts) {
	t.Helper()
	opts := leavingOpts(t)
	t.Cleanup(func() { _ = syscall.Kill(waitForPIDFile(t, filepath.Join(opts.Dir, "pid")), syscall.SIGKILL) })
	script := `(while :; do echo line; done) & echo $! > pid.new; mv pid.new pid`
	return Stage{Name: "/bin/sh", Args: []string{"-c", script}}, opts
}

// leavingOpts are for commands whose programs go on after them.
func leavingOpts(t *testing.T) ExecOpts {
	t.Helper()
	dir := t.TempDir()
	box := &confine.Confinement{Roots: []string{dir}, HostExecution: true, Network: confine.NetworkDirectIP}
	launch := AgentLaunch(LaunchAgentCommand, "flood fixture", box).WithPathAuthority(confine.NativeLaunchPaths(dir))
	return ExecOpts{Launch: launch, Dir: dir, NoTimeout: true}
}

func waitWithOutput(t *testing.T, out io.Writer) {
	t.Helper()
	stage, opts := floodingCommand(t)
	cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), stage.Name, stage.Args, opts)
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	cmd.Stdout, cmd.WaitDelay = out, shortWait
	group, err := StartInOwnGroup(context.WithoutCancel(t.Context()), cmd)
	testutil.FailErr(t, "start", err)
	_ = group.Wait() // the output is still open
}

// slowWriter takes longer over each write than a command is waited for.
type slowWriter struct {
	returned <-chan struct{}
	late     atomic.Bool
}

func (w *slowWriter) Write(p []byte) (int, error) {
	select {
	case <-w.returned:
		w.late.Store(true)
	case <-time.After(6 * shortWait):
	}
	return len(p), nil
}

// A wait returns only after the last write to the command's writers, although a
// program that the command left keeps writing. The race detector judges the
// plain buffer.
func TestNothingIsWrittenOnceAWaitHasReturned(t *testing.T) {
	t.Run("a plain buffer", func(t *testing.T) {
		var out bytes.Buffer
		waitWithOutput(t, &out)
		if held := out.Len(); held == 0 {
			t.Error("no output was kept")
		}
		out.Reset()
	})
	t.Run("a slow writer", func(t *testing.T) {
		returned := make(chan struct{})
		out := &slowWriter{returned: returned}
		waitWithOutput(t, out)
		close(returned)
		time.Sleep(shortWait) // for a write that should not be there
		if out.late.Load() {
			t.Error("a write was under way when the wait returned")
		}
	})
}

// A later stage that reads nothing holds up the writes to it only while it runs.
func TestAStageThatReadsNothingDoesNotKeepAWait(t *testing.T) {
	stage, opts := floodingCommand(t)
	done := make(chan error, 1)
	go func() {
		_, err := RunPipeline(t.Context(), []Stage{stage, {Name: "sleep", Args: []string{"1"}}}, opts)
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the pipeline did not return after its last stage")
	}
}

// A stage that has ended can leave a program that holds its input open and never
// reads. The stage before it then ends after its wait limit, also when
// the run is canceled.
func TestAProgramThatNeverReadsDoesNotKeepThePipeline(t *testing.T) {
	for name, test := range map[string]struct {
		producer string
		cancel   bool
	}{
		"the producer has ended":   {producer: "head -c 120000 /dev/zero"},
		"the producer is canceled": {producer: "head -c 120000 /dev/zero; sleep 60", cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			stage, opts := floodingCommand(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			producer, consumer := stage, stage
			producer.Args = []string{"-c", test.producer}
			consumer.Args = []string{"-c", `exec 3<&0; sleep 60 >/dev/null 2>&1 & echo $! > pid.new; mv pid.new pid`}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = runPipeline(ctx, []Stage{producer, consumer}, opts, shortWait)
			}()
			if test.cancel {
				waitForPIDFile(t, filepath.Join(opts.Dir, "pid"))
				cancel()
			}
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the pipeline waits for a program that never reads")
			}
		})
	}
}

// A stage that reads late still gets everything that the one before it wrote,
// although that one ended longer ago than a command's output is waited for.
func TestALateReaderGetsAllOfTheOutput(t *testing.T) {
	stages := []Stage{{Name: "head", Args: []string{"-c", "120000", "/dev/zero"}}, {Name: "/bin/sh", Args: []string{"-c", "sleep 1; wc -c"}}}
	result, err := runPipeline(t.Context(), stages, leavingOpts(t), shortWait)
	testutil.FailErr(t, "run", err)
	if got := strings.TrimSpace(string(result.Output)); got != "120000" {
		t.Errorf("the reader got %s bytes, want 120000", got)
	}
}
